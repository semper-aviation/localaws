-- localaws's stand-in for the RDS aws_lambda extension, with the same
-- signatures for aws_lambda.invoke and aws_commons.create_lambda_function_arn.
-- It records each payload and notifies localaws, which invokes the function. A row is only visible -- and the NOTIFY only
-- delivered -- once the writing transaction commits; RDS invokes inside the
-- transaction, so a rolled-back write still fires there and does not here.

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

CREATE OR REPLACE FUNCTION aws_commons.create_lambda_function_arn(
  function_name text,
  region text
) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT function_name || ':' || region
$$;

CREATE OR REPLACE FUNCTION aws_lambda.invoke(
  arn text,
  payload json,
  invocation_type text
) RETURNS void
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
