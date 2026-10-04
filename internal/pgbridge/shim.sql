-- localaws's stand-in for the RDS aws_lambda extension, with the same
-- signatures for aws_lambda.invoke and aws_commons.create_lambda_function_arn.
-- It records each payload and notifies localaws, which invokes the function.
--
-- Like RDS, it raises (aborting the statement that fired the trigger) when
-- Lambda would reject the call: a payload over Lambda's limit, or a function
-- that does not exist. By default the row is only visible -- and the NOTIFY
-- only delivered -- once the writing transaction commits. With
-- postgres.immediate, the row is written over a dblink loopback connection
-- instead, so, as on RDS, the function can run before the commit and a
-- rolled-back write still fires.

CREATE SCHEMA IF NOT EXISTS aws_commons;
CREATE SCHEMA IF NOT EXISTS aws_lambda;
CREATE SCHEMA IF NOT EXISTS localaws;

CREATE TABLE IF NOT EXISTS localaws.lambda_invocations (
  id              bigserial PRIMARY KEY,
  function_arn    text        NOT NULL,
  payload         json        NOT NULL,
  invocation_type text        NOT NULL,
  status          text        NOT NULL DEFAULT 'pending',
  created_at      timestamptz NOT NULL DEFAULT now(),
  started_at      timestamptz,
  finished_at     timestamptz,
  request_id      text,
  error           text
);

CREATE INDEX IF NOT EXISTS lambda_invocations_pending
  ON localaws.lambda_invocations (id) WHERE status = 'pending';

-- The functions that exist: those localaws runs plus postgres.externalFunctions.
-- localaws rewrites it on every install; while it is empty, nothing is refused.
CREATE TABLE IF NOT EXISTS localaws.functions (
  name text PRIMARY KEY
);

-- dispatch ('immediate' or 'after_commit') and environment (the suffix a
-- function name may leave off), written on every install.
CREATE TABLE IF NOT EXISTS localaws.settings (
  key   text PRIMARY KEY,
  value text NOT NULL
);

CREATE OR REPLACE FUNCTION localaws.setting(setting_key text) RETURNS text
LANGUAGE sql STABLE AS $$
  SELECT value FROM localaws.settings WHERE key = setting_key
$$;

-- Must match FunctionName in bridge.go: a full ARN, the "<name>:<region>"
-- create_lambda_function_arn returns, or a bare name.
CREATE OR REPLACE FUNCTION localaws.function_name(arn text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE
    WHEN starts_with(arn, 'arn:') AND strpos(arn, ':function:') > 0
      THEN split_part(substr(arn, strpos(arn, ':function:') + length(':function:')), ':', 1)
    WHEN strpos(arn, ':') > 0
      THEN regexp_replace(arn, ':[^:]*$', '')
    ELSE arn
  END
$$;

CREATE OR REPLACE FUNCTION aws_commons.create_lambda_function_arn(
  function_name text,
  region text
) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT function_name || ':' || region
$$;

CREATE OR REPLACE PROCEDURE localaws.record_invocation(
  arn text,
  payload json,
  invocation_type text
)
LANGUAGE plpgsql AS $$
DECLARE
  invocation_id bigint;
BEGIN
  INSERT INTO localaws.lambda_invocations (function_arn, payload, invocation_type)
  VALUES (arn, payload, invocation_type)
  RETURNING id INTO invocation_id;
  PERFORM pg_notify('localaws_lambda_invoke', invocation_id::text);
END
$$;

CREATE OR REPLACE FUNCTION localaws.conninfo_quote(value text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT '''' || replace(replace(value, E'\\', E'\\\\'), '''', E'\\''') || ''''
$$;

-- A connection back to this database as the current role, over the local
-- socket and without a password. dblink allows that only for a superuser,
-- and pg_hba.conf must trust (or peer-authenticate) local connections, as
-- the official postgres image does. Reading unix_socket_directories needs
-- pg_read_all_settings; a role without it is not a superuser, so dblink
-- refuses it anyway and the guard only lets dblink give the reason.
CREATE OR REPLACE FUNCTION localaws.loopback_conninfo() RETURNS text
LANGUAGE sql STABLE AS $$
  SELECT concat_ws(' ',
    CASE WHEN pg_has_role('pg_read_all_settings', 'USAGE')
              AND trim(split_part(current_setting('unix_socket_directories'), ',', 1)) <> ''
      THEN 'host=' || localaws.conninfo_quote(trim(split_part(current_setting('unix_socket_directories'), ',', 1)))
    END,
    'port=' || current_setting('port'),
    'dbname=' || localaws.conninfo_quote(current_database()),
    'user=' || localaws.conninfo_quote(current_user),
    'application_name=localaws_immediate_dispatch')
$$;

-- Runs one statement on its own connection, so it commits whatever this
-- transaction does. dblink may live in any schema.
CREATE OR REPLACE FUNCTION localaws.loopback_exec(statement text) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
  EXECUTE format('SELECT %I.dblink_exec($1, $2)',
    (SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
     WHERE e.extname = 'dblink'))
  USING localaws.loopback_conninfo(), statement;
END
$$;

CREATE OR REPLACE FUNCTION aws_lambda.invoke(
  arn text,
  payload json,
  invocation_type text
) RETURNS void
LANGUAGE plpgsql AS $$
DECLARE
  fn text := localaws.function_name(arn);
  env text := localaws.setting('environment');
  payload_bytes integer := octet_length(payload::text);
  -- Lambda's request limits: 1 MB for an async (Event) invoke, 6 MB otherwise.
  max_bytes integer := CASE WHEN invocation_type = 'Event' THEN 1048576 ELSE 6291456 END;
BEGIN
  IF payload_bytes > max_bytes THEN
    RAISE EXCEPTION 'RequestEntityTooLargeException: the % payload for % is % bytes; Lambda accepts at most %',
      invocation_type, fn, payload_bytes, max_bytes;
  END IF;

  IF EXISTS (SELECT 1 FROM localaws.functions)
     AND NOT EXISTS (SELECT 1 FROM localaws.functions f
                     WHERE f.name = fn OR f.name = fn || '-' || env) THEN
    RAISE EXCEPTION 'ResourceNotFoundException: Function not found: %', arn
      USING HINT = 'localaws knows the functions in its manifest and postgres.externalFunctions.';
  END IF;

  IF localaws.setting('dispatch') = 'immediate' THEN
    BEGIN
      PERFORM localaws.loopback_exec(format('CALL localaws.record_invocation(%L, %L, %L)',
        arn, payload::text, invocation_type));
      RETURN;
    EXCEPTION WHEN OTHERS THEN
      RAISE NOTICE 'localaws: could not record the invocation of % outside this transaction (%); it runs after this transaction commits instead',
        fn, SQLERRM;
    END;
  END IF;

  CALL localaws.record_invocation(arn, payload, invocation_type);
END
$$;
