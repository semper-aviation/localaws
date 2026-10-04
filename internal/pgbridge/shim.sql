-- localaws's stand-in for the RDS aws_lambda extension, with the overloads
-- and result columns RDS documents for aws_lambda.invoke and
-- aws_commons.create_lambda_function_arn
-- (https://docs.aws.amazon.com/AmazonRDS/latest/UserGuide/PostgreSQL-Lambda-functions.html).
-- It records each payload and notifies localaws, which invokes the function.
--
-- Like RDS, it raises (aborting the statement that fired the trigger) when
-- Lambda would reject the call: a payload over Lambda's limit, or a function
-- that does not exist. By default the row is only visible -- and the NOTIFY
-- only delivered -- once the writing transaction commits. With
-- postgres.immediate, the row is written over a dblink loopback connection
-- instead, so, as on RDS, the function can run before the commit and a
-- rolled-back write still fires.
--
-- It never waits for the function: every call returns what an Event call
-- returns (status 202, no payload), and a DryRun call returns 204 without
-- invoking anything.

CREATE SCHEMA IF NOT EXISTS aws_commons;
CREATE SCHEMA IF NOT EXISTS aws_lambda;
CREATE SCHEMA IF NOT EXISTS localaws;

DO $$
BEGIN
  CREATE TYPE aws_commons._lambda_function_arn_1 AS (function_name text, region text);
EXCEPTION WHEN duplicate_object THEN NULL;
END
$$;

-- Earlier versions of this shim (and no-op test stubs) declared
-- invoke(text, json, text) returning void and a create_lambda_function_arn
-- returning text. RDS has neither, and they would make calls ambiguous.
DROP FUNCTION IF EXISTS aws_lambda.invoke(text, json, text);
DO $$
BEGIN
  IF (SELECT prorettype FROM pg_proc
      WHERE oid = to_regprocedure('aws_commons.create_lambda_function_arn(text, text)')) = 'text'::regtype THEN
    DROP FUNCTION aws_commons.create_lambda_function_arn(text, text);
  END IF;
END
$$;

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

-- Must match FunctionName in bridge.go. A trigger names a function the ways
-- Lambda accepts (a name, a partial or full ARN, any of them with a
-- qualifier), and the shim may append ":<region>"; function names contain
-- no colon, so the name ends at the first one.
CREATE OR REPLACE FUNCTION localaws.function_name(arn text) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT split_part(
    CASE WHEN strpos(arn, ':function:') > 0
      THEN substr(arn, strpos(arn, ':function:') + length(':function:'))
      ELSE arn
    END, ':', 1)
$$;

CREATE OR REPLACE FUNCTION aws_commons.create_lambda_function_arn(
  function_name text,
  region text DEFAULT NULL
) RETURNS aws_commons._lambda_function_arn_1
LANGUAGE sql IMMUTABLE AS $$
  SELECT ROW($1, $2)::aws_commons._lambda_function_arn_1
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

-- The body of every aws_lambda.invoke overload.
CREATE OR REPLACE FUNCTION localaws.invoke(
  function_name text,
  region text,
  payload json,
  invocation_type text,
  log_type text,
  qualifier text,
  OUT status_code integer,
  OUT executed_version text,
  OUT log_result text
)
LANGUAGE plpgsql AS $$
DECLARE
  -- What the function is recorded as: the name or ARN, with the region
  -- appended when one was given apart from a name.
  target text := CASE WHEN region IS NULL OR function_name LIKE 'arn:%'
                   THEN function_name ELSE function_name || ':' || region END;
  fn text := localaws.function_name(function_name);
  name_qualifier text := nullif(split_part(
    CASE WHEN strpos(function_name, ':function:') > 0
      THEN substr(function_name, strpos(function_name, ':function:') + length(':function:'))
      ELSE function_name
    END, ':', 2), '');
  env text := localaws.setting('environment');
  payload_bytes integer := octet_length(payload::text);
  max_bytes integer;
BEGIN
  -- Lambda's values, case-sensitive; a NULL leaves Lambda's default.
  invocation_type := coalesce(invocation_type, 'RequestResponse');
  IF invocation_type NOT IN ('RequestResponse', 'Event', 'DryRun') THEN
    RAISE EXCEPTION 'aws_lambda.invoke: invocation_type must be RequestResponse, Event or DryRun (case-sensitive), not %', invocation_type;
  END IF;
  IF coalesce(log_type, 'None') NOT IN ('None', 'Tail') THEN
    RAISE EXCEPTION 'aws_lambda.invoke: log_type must be None or Tail (case-sensitive), not %', log_type;
  END IF;
  -- RDS raises when region or qualifier contradicts function_name.
  IF region IS NOT NULL AND function_name LIKE 'arn:%' AND region <> split_part(function_name, ':', 4) THEN
    RAISE EXCEPTION 'aws_lambda.invoke: region % conflicts with the region in %', region, function_name;
  END IF;
  IF qualifier IS NOT NULL AND name_qualifier IS NOT NULL AND qualifier <> name_qualifier THEN
    RAISE EXCEPTION 'aws_lambda.invoke: qualifier % conflicts with the qualifier in %', qualifier, function_name;
  END IF;

  -- Lambda's request limits: 1 MB for an async (Event) invoke, 6 MB otherwise.
  max_bytes := CASE WHEN invocation_type = 'Event' THEN 1048576 ELSE 6291456 END;
  IF payload_bytes > max_bytes THEN
    RAISE EXCEPTION 'RequestEntityTooLargeException: the % payload for % is % bytes; Lambda accepts at most %',
      invocation_type, fn, payload_bytes, max_bytes;
  END IF;

  IF EXISTS (SELECT 1 FROM localaws.functions)
     AND NOT EXISTS (SELECT 1 FROM localaws.functions f
                     WHERE f.name = fn OR f.name = fn || '-' || env) THEN
    RAISE EXCEPTION 'ResourceNotFoundException: Function not found: %', target
      USING HINT = 'localaws knows the functions in its manifest and postgres.externalFunctions.';
  END IF;

  -- Lambda answers 204 to a DryRun, 202 to an Event and 200 to a
  -- RequestResponse; the shim does not wait, so a RequestResponse call gets
  -- what an Event call gets.
  IF invocation_type = 'DryRun' THEN
    status_code := 204;
    RETURN;
  END IF;
  status_code := 202;

  IF localaws.setting('dispatch') = 'immediate' THEN
    BEGIN
      PERFORM localaws.loopback_exec(format('CALL localaws.record_invocation(%L, %L, %L)',
        target, payload::text, invocation_type));
      RETURN;
    EXCEPTION WHEN OTHERS THEN
      RAISE NOTICE 'localaws: could not record the invocation of % outside this transaction (%); it runs after this transaction commits instead',
        fn, SQLERRM;
    END;
  END IF;

  CALL localaws.record_invocation(target, payload, invocation_type);
END
$$;

CREATE OR REPLACE FUNCTION aws_lambda.invoke(
  IN function_name text,
  IN payload json,
  IN region text DEFAULT NULL,
  IN invocation_type text DEFAULT 'RequestResponse',
  IN log_type text DEFAULT 'None',
  IN context json DEFAULT NULL,
  IN qualifier varchar(128) DEFAULT NULL,
  OUT status_code integer,
  OUT payload json,
  OUT executed_version text,
  OUT log_result text
)
LANGUAGE sql AS $$
  SELECT r.status_code, NULL::json, r.executed_version, r.log_result
  FROM localaws.invoke($1, $3, $2, $4, $5, $7) r
$$;

CREATE OR REPLACE FUNCTION aws_lambda.invoke(
  IN function_name aws_commons._lambda_function_arn_1,
  IN payload json,
  IN invocation_type text DEFAULT 'RequestResponse',
  IN log_type text DEFAULT 'None',
  IN context json DEFAULT NULL,
  IN qualifier varchar(128) DEFAULT NULL,
  OUT status_code integer,
  OUT payload json,
  OUT executed_version text,
  OUT log_result text
)
LANGUAGE sql AS $$
  SELECT r.status_code, NULL::json, r.executed_version, r.log_result
  FROM localaws.invoke(($1).function_name, ($1).region, $2, $3, $4, $6) r
$$;

CREATE OR REPLACE FUNCTION aws_lambda.invoke(
  IN function_name text,
  IN payload jsonb,
  IN region text DEFAULT NULL,
  IN invocation_type text DEFAULT 'RequestResponse',
  IN log_type text DEFAULT 'None',
  IN context jsonb DEFAULT NULL,
  IN qualifier varchar(128) DEFAULT NULL,
  OUT status_code integer,
  OUT payload jsonb,
  OUT executed_version text,
  OUT log_result text
)
LANGUAGE sql AS $$
  SELECT r.status_code, NULL::jsonb, r.executed_version, r.log_result
  FROM localaws.invoke($1, $3, $2::json, $4, $5, $7) r
$$;

CREATE OR REPLACE FUNCTION aws_lambda.invoke(
  IN function_name aws_commons._lambda_function_arn_1,
  IN payload jsonb,
  IN invocation_type text DEFAULT 'RequestResponse',
  IN log_type text DEFAULT 'None',
  IN context jsonb DEFAULT NULL,
  IN qualifier varchar(128) DEFAULT NULL,
  OUT status_code integer,
  OUT payload jsonb,
  OUT executed_version text,
  OUT log_result text
)
LANGUAGE sql AS $$
  SELECT r.status_code, NULL::jsonb, r.executed_version, r.log_result
  FROM localaws.invoke(($1).function_name, ($1).region, $2::json, $3, $4, $6) r
$$;
