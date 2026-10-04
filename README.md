# localaws

Runs a project's Node.js Lambdas on your machine with the services they talk
to, so a change can be tested end to end before it is deployed. Nothing it
catches leaves your machine: no email, Slack message, SMS, push notification
or webhook reaches a real person.

It is one Go binary. It does not use LocalStack and runs nothing in Docker.

| Piece | What localaws does |
|---|---|
| **Lambda** | Each function in the manifest, run by a Node process that speaks the Lambda Runtime API, in UTC unless its stack sets `TZ`, with Lambda's runtime variables. Warm environments are reused, then recycled after a rebuild, and frozen between events as Lambda freezes them, so work a handler leaves running waits for the next event. The function's timeout is enforced, and so is Lambda's INIT limit (10 seconds plus the timeout; none while `--inspect` is on): a module that never finishes loading fails its event with `Sandbox.Timedout`. Handlers behave as the managed runtime does: nodejs22.x up to Node 22 (a plain function's return value is ignored, `callback` waits for the event loop to empty unless `callbackWaitsForEmptyEventLoop` is false, and an `async` handler whose promise can never settle fails with `Runtime.NodejsExit`), nodejs24.x from Node 24 (handlers are awaited; callback handlers are refused). Set `LOCALAWS_LAMBDA_RUNTIME=nodejs22.x` (or `nodejs24.x`) in a function's environment to choose regardless of the local Node. ES module handlers (`.mjs`, `"type": "module"`, top-level await) load with `import()`. Invoke refuses a payload that isn't JSON or is over Lambda's limit (6 MB, 1 MB for an `Event`). Failed async events are retried twice, keeping their request id. Functions with a function URL get a local one (payload format 2.0). |
| **Postgres triggers** | A local database gets a stand-in for RDS's `aws_lambda.invoke`, so triggers that invoke Lambdas invoke the local functions. |
| **SQS** | Standard and FIFO queues (JSON protocol) with visibility timeouts, long polling, delays, deduplication and dead-letter redrive (each message goes back to the queue it came from). A standard queue keeps a message group id, as fair queues do, and refuses a deduplication id. A send to a queue nobody declared fails with `QueueDoesNotExist`, and so does a whole batch call. A FIFO queue refuses a receipt handle that has expired or been replaced by a later receive, as SQS does; deduplication ids are kept for their five minutes across restarts. Requests are checked as SQS checks them: a message's size (1 MiB, attributes included), characters, attributes and group and deduplication ids; batch entry ids and a batch's 1 MiB total; the ranges of `MaxNumberOfMessages`, `WaitTimeSeconds`, `VisibilityTimeout` (12 hours from the receive at most) and `DelaySeconds`; and a second `PurgeQueue` within 60 seconds. Queues that feed a Lambda are polled the way its event source mapping polls them: a batch is cut at Lambda's 6 MB payload limit, a FIFO queue ignores the batching window, and with `ReportBatchItemFailures` an empty, missing or unknown `itemIdentifier` fails the whole batch. |
| **EventBridge** | `cron(...)` and `rate(...)` schedules (off by default; run one on demand), with EventBridge's syntax rules. Rules with an event pattern, using any of EventBridge's comparison operators, receive S3 "Object Created" and "Object Deleted" events from buckets that send them. A rule with both runs its schedule only when schedules are on. A FIFO queue target gets the rule's name as its message group and the event id as its deduplication id. |
| **S3** | Path-style S3 backed by plain files, with multipart uploads, conditional requests and presigned URLs, which expire. Keys are case-sensitive, even on a macOS disk that is not. Bucket names follow S3's naming rules. Objects are served with `Content-Security-Policy: sandbox`, so HTML stored there cannot run script against localaws. A request S3 would refuse fails the same way: a `Content-MD5` that does not match, a key over 1,024 bytes, user metadata over 2 KB, more than 10 tags, a multipart part other than the last under 5 MiB, or a part whose ETag does not match. |
| **KMS** | Encrypt, Decrypt and GenerateDataKey under a key kept in the data directory. Responses name the key by its key ARN, as KMS does; an alias stands for a key of its own. |
| **Secrets Manager** | `GetSecretValue` for the secrets in `localaws.json`, by name or ARN. Each secret has one version, `AWSCURRENT`. |
| **SendGrid** | Mail is caught once it passes the checks SendGrid documents: a `to` in every personalization and no address twice in one, at most 1,000 recipients, a subject unless there is a template, non-empty content with `text/plain` before `text/html`, at most 10 unique ASCII categories, `send_at` no more than 72 hours ahead, not both `reply_to` and `reply_to_list`, base64 attachments with a filename, and 30MB in all. Custom args keep their JSON types, as the live API does (its docs say strings only), and `localaws webhook sendgrid` reports each recipient with its own personalization's args and the fields SendGrid gives that event type. Email validation answers Invalid for a malformed address, a local part starting `invalid` or an `.invalid` domain, and Risky for a local part starting `risky`. |
| **Slack** | `chat.postMessage` (refusing blocks over Block Kit's limits and more than 100 attachments, and truncating text over 40,000 characters as Slack does) and `files.uploadV2` are caught; `conversations.list` pages through the configured channels plus every channel the code posts to. `slack.strict` answers `channel_not_found` for others. Uploads not completed within an hour are dropped. |
| **Twilio** | SMS is caught: a Messaging Service send with no `From` starts `accepted` (otherwise `queued`), a `To` Twilio can't route fails with 21211, and a body over 1,600 characters with 21617. Twilio's test `To` numbers fail as documented: +15005550001 (21211), +15005550002 (21612), +15005550003 (21408), +15005550004 (21610, unsubscribed) and +15005550009 (21614). Each message gets the status callbacks Twilio sends: `queued` (Messaging Service sends only), `sent`, `delivered`. Lookup v2 normalises and validates numbers for the US and Canada (and the rest of +1), GB, IE, FR, DE, ES, IT, NL, CH, AU, NZ, MX, BR, JP, IN, ZA and AE, national (with `CountryCode`) or E.164; other countries answer `INVALID_COUNTRY_CODE`. Status callbacks go to a message's own `StatusCallback` when it has one. |
| **Push notifications** | Firebase Cloud Messaging sends are caught. More than 500 tokens or a data value that is not a string fails the whole call, as the Admin SDK does; a reserved data key (`from`, `message_type`, `google.*`, `gcm.notification.*`) fails every token. A token starting with `invalid` fails like an expired one; `invalid-argument`, `mismatched`, `internal-error` or `unavailable` give those FCM errors. |
| **Stripe** | PaymentIntents: create, update (the fields Stripe documents; an unknown parameter fails), confirm, capture (in full or in part), cancel, refusing what Stripe refuses (empty parameters; an amount that is fractional, under $0.50 or over eight digits; a value outside an enumeration; `return_url` without `confirm=true` or not a URL; confirming with no payment method; capturing more than is held) and replaying requests that repeat an `Idempotency-Key` (a repeat while the first still runs gets 409). With no `capture_method` an intent captures asynchronously, Stripe's default. Each change sends the signed `payment_intent.*` and `charge.*` events Stripe would, each with the object as it was then and the request that caused it; canceling a hold refunds its charge. A confirmation token or payment method containing `insufficient_funds`, `lost_card`, `stolen_card`, `expired_card`, `incorrect_cvc`, `processing_error` or `decline` fails with that card error, as do Stripe's own test payment methods such as `pm_card_visa_chargeDeclined`; one containing `3ds` requires authentication. Stripe.js's real tokens can't say that, so `localaws stripe next <outcome>` picks the next confirmation's outcome instead. |
| **HubSpot** | An in-memory CRM: objects (single, batch, search), v4 associations (labels, read from either side; batch create, read, archive and label archive) and property definitions. Reading or updating an object it has never seen creates it empty. A contact's email is unique (on create, update and upsert), values are checked against the property definitions you give it, and searches and batches are held to HubSpot's documented limits. As in HubSpot, creating a labelled association replaces the labels the pair had, archiving its unlabelled type removes the whole association, and archiving an object removes its associations. |
| **Outbound webhooks** | Any URL configured as a hook (`/_hooks/<name>`) is caught. You choose what each one answers, to test failure handling; `hooks respond <name> 0` goes back to the configured answer. |
| **Inbound webhooks** | `localaws webhook <provider>` sends a signed Stripe, Twilio, SendGrid, Persona, Checkout.com or Nylas webhook to the local function that receives it, so its signature check runs for real. |
| **Partner APIs** | HTTP APIs you list are recorded on first use and played back after that, including AWS services such as Bedrock (re-signed with your credentials while recording). `localaws replay fail` scripts an outage. Throttles, timeouts, auth failures (401, 403, 407, 408, 429) and 5xx answers are passed on but never recorded. |

State survives restarts (queues, captured messages, HubSpot, Stripe,
invocation history, S3, recordings) in the data directory. `localaws reset
[component]` forgets it, whether or not localaws is running; it keeps the
real upstreams localaws remembered for recorded partner APIs.

## Install

Releases carry a binary for macOS and Linux on amd64 and arm64:

```bash
gh release download --repo semper-aviation/localaws --pattern 'localaws_darwin_arm64.tar.gz' --output - | tar -xz localaws   # the latest release
```

A project usually pins a version with a small wrapper script that
downloads it on first use. To build from source instead, run `./dev.sh build`.
That uses a local Go toolchain if there is one, otherwise the `golang`
Docker image.

## What a project provides

- **`localaws.json`**: settings (below). localaws looks for it in the
  working directory and each parent up to the repository root (or your home
  directory), as `localaws.json` or `tools/localaws/localaws.json`;
  `--config <path>` (or `--config=<path>`) overrides that.
- **A manifest**: the functions, queues, event source mappings, rules and
  buckets, generated from the project's infrastructure code. See
  [MANIFEST.md](MANIFEST.md).
- **Built handlers**: localaws runs compiled JavaScript; it does not build
  anything.
- **Base-URL overrides** in the code for each non-AWS service it should fake.
  The AWS SDK already reads `AWS_ENDPOINT_URL_<SERVICE>`. For the others,
  add an override where each client is built: an environment variable that,
  when set, replaces the service's base URL. Then list those variables under
  `serviceUrlEnv`.

[examples/](examples/) has a minimal config and manifest.

## Using it

```bash
localaws serve [--schedules] [--no-postgres]   # start it (foreground)
localaws env                                   # lines for the app's env file
localaws doctor                                # check builds, env files, server, database
```

`localaws env` prints:
- the AWS endpoint variables
- each fake's base URL
- the queue URLs
- the recorded partner APIs
- placeholders for keys the env files leave empty

Add those lines to the app's env file and restart the app; remove them to
talk to the real services again.

There are three ways in, all backed by the same API:
- **`localaws tui`:** a terminal UI with invocations and their logs, functions, queues, schedules, the outbox, HubSpot, Stripe, recordings and hooks.
- **The dashboard:** <http://127.0.0.1:4566/_localaws/>.
- **The CLI:**

```bash
localaws status                                  # one-screen summary
localaws functions                               # every function and what triggers it
localaws invoke <function> '{"id":"123"}'        # --event for an async invoke
localaws logs [function]                         # recent invocations
localaws logs <request-id>                       # one invocation: event, logs, response
localaws rerun <request-id>                      # run the same event again after a fix (events over 64 KiB only until localaws restarts)
localaws schedule run <function>                 # fire a scheduled function now

localaws outbox                                  # everything the code tried to send
localaws sms                                     # …or mail, slack, push
localaws show <id>                               # one message in full

localaws webhook stripe payment_intent.succeeded pi_…
localaws webhook twilio delivered SM…
localaws webhook sendgrid bounce                 # for the latest caught email
localaws webhook persona inquiry.completed --body @event.json
localaws hooks respond zapier 503                # make a hook's deliveries fail

localaws hubspot ls deals
localaws hubspot put deals 123456 dealname="Example" dealstage=closedwon
localaws stripe ls
localaws stripe next insufficient_funds          # the next confirmation fails so, whatever its token
localaws replay ls
localaws replay mode FLIGHTAWARE_API_URL replay  # offline: never call the real API
localaws replay fail BEDROCK_RUNTIME_BASE_URL 429 3  # throttle the next three calls (SDKs retry twice)
localaws replay clear BEDROCK_RUNTIME_BASE_URL   # or all

localaws sqs ls | peek <queue> | redrive <dlq>
localaws reset outbox                            # or sqs, hubspot, stripe, invocations, replay, hooks, s3, all
```

Function names may leave off the environment suffix
(`payment-notifications` for `payment-notifications-sandbox`).

The CLI and TUI check that the server on the port is this checkout's (by
its data directory); another checkout's server can be read but not changed.
`rerun` and `schedule run` exit non-zero when the function fails.

## Function environments

Each function gets, in order (later wins):
1. the environment `localaws serve` was started in
2. the `envFiles`, read like the `dotenv` package reads them
3. Lambda's `TZ=:UTC` (`TZ` isn't reserved, so the layers below may set it)
4. the manifest's `environment` for the function
5. `envDefaults`, only for keys still empty
6. localaws's URLs: `serviceUrlEnv`, `hookUrlEnv`, `queueUrlEnv` and the replay proxies
7. `functionEnv`
8. `functionOverrides.<function>.env`
9. the region, the AWS endpoints and, unless `awsCredentials`
   is `"inherit"`, dummy AWS credentials
10. Lambda's reserved runtime variables (`_HANDLER`, `LAMBDA_TASK_ROOT`,
    `AWS_LAMBDA_FUNCTION_NAME`, `AWS_EXECUTION_ENV` and the rest)

A `null` value in `functionEnv` or an override unsets a variable. A value can also be one of these
markers, which are expanded per function:

| Marker | Becomes |
|---|---|
| `localaws:sqs-url:<queue>` | The queue's local URL |
| `localaws:function-url:<function>` | The function's local function URL |
| `localaws:sendgrid-public-key` | The public key localaws signs SendGrid events with |

## Configuration

`localaws.json` allows `//` comment lines. Unknown keys are an error.
Paths in `manifest`, `repoRoot` and `dataDir` are relative to the file.
Paths in `envFiles`, `watch` and `doctor` are relative to `repoRoot`.

| Key | Default | |
|---|---|---|
| `port` | `4566` | Listens on `127.0.0.1` only |
| `manifest` | (required) | See [MANIFEST.md](MANIFEST.md) |
| `repoRoot` | `../..` | Handler paths in the manifest are relative to it |
| `dataDir` | `.data` | Saved state; keep it out of version control |
| `accountId`, `region` | `000000000000`, `us-east-2` | Used in ARNs and queue URLs |
| `node`, `nodeArgs` | `node`, none | How each function's process is started |
| `envFiles` | none | Variables every function gets |
| `envDefaults` | none | Applied only where the env files leave a key empty: placeholder keys the code refuses to start without |
| `functionEnv` | none | Applied to every function after its own environment; `null` unsets |
| `functionOverrides` | none | Per function (with or without the environment suffix; a name that matches no function is an error): `{ "env": {...}, "disabled": true, "awsCredentials": "inherit" }` |
| `serviceUrlEnv` | none | Variable → fake: `sendgrid`, `slack`, `twilio`, `stripe`, `hubspot` or `push`. Set to that fake's URL for functions; printed by `localaws env` |
| `hookUrlEnv` | none | Variable → hook name. Set to `/_hooks/<name>`, which records each request and answers what `hooks` says |
| `queueUrlEnv` | none | Variable → queue name, for code that reads a queue URL from its environment |
| `hooks` | none | Per hook: `{ "status": 503, "body": {...} }` (status 200-599, default 200) |
| `replay` | none | Variable → `{ "mode", "upstream", "matchBody", "sigv4" }`. Modes: `auto` (play back, record what is missing), `replay`, `record`, `passthrough`; anything else is an error. A mode changed at runtime survives restarts until this file changes that variable's mode. The upstream defaults to the variable's value in the env files. `sigv4` names an AWS service to sign for (e.g. `"bedrock"`): the caller's signature is dropped and the request re-signed with the credentials localaws runs with, which only recording needs |
| `webhooks` | none | Provider → `{ "function", "secretEnv", "urlEnv", "authorizationEnv" }`: the function that receives that provider's webhooks and the variables in its environment `localaws webhook` signs with. `urlEnv` (Twilio) holds the URL Twilio signs, for messages without their own `StatusCallback`; `authorizationEnv` (Checkout.com) the `Authorization` header |
| `secrets` | none | Secret name → value (a string, or JSON that is sent as a string) |
| `slack.channels` | none | `[{ "name", "id", "member", "archived" }]` that `conversations.list` reports up front; `member: false` answers `not_in_channel`, `archived: true` answers `is_archived` |
| `slack.strict` | `false` | Answer `channel_not_found` for channels not listed, instead of adding them. Configured channels keep their flags across restarts |
| `hubspot.strict` | `false` | Answer 404 (207 in a batch) for reads and updates of unknown objects instead of creating them empty |
| `hubspot.properties` | none | Keyed `"<objectType>/<name>"`: `{ "label", "type", "fieldType", "options" }`. `getByName` serves them, and writes are refused as HubSpot would: a value missing from an enumeration's options, or a `number` that is not one. Search filters match an `enumeration` case-sensitively |
| `hubspot.associationTypes` | contacts, companies, deals | Keyed `"<fromType>/<toType>"`: `{ "defaultTypeId", "inverseDefaultTypeId" }`, the unlabelled type every association between the two carries and its id read from the other side. Built in between contacts, companies and deals |
| `hubspot.associationLabels` | `Primary` | Association type id → label. A label's id read from the other side stays the same |
| `twilio.autoStatusCallbacks` | `false` | Send the status callbacks Twilio would for a delivered message |
| `stripe.autoWebhooks` | `false` | Send the events Stripe would for each PaymentIntent and charge change |
| `awsCredentials` | `"dummy"` | `"inherit"` passes your shell's AWS credentials through, for functions that call real AWS services; `functionOverrides` can set it per function |
| `freezeIdleFunctions` | `true` | Freeze an environment between events, as Lambda does; `false` keeps it running, e.g. for a debugger |
| `watch` | none | Directories whose changes restart warm functions (a rebuild) |
| `schedules` | off | `{ "enabled": true, "only": [functions] }`; same as `serve --schedules` |
| `asyncRetryDelaysSeconds` | `[5, 10]` | Lambda waits about 1 and 2 minutes |
| `sqsFailureVisibilitySeconds` | the queue's | How long a failed batch stays invisible; AWS uses the queue's visibility timeout |
| `functionConcurrency` | `1` | Environments per function, unless the manifest reserves fewer |
| `postgres` | on, local hosts | `{ "enabled", "url", "allowedHosts", "pendingMaxAgeMinutes", "externalFunctions", "immediate" }`. Without `url`, connects with `POSTGRES_HOST`, `_PORT`, `_USERNAME`, `_PASSWORD`, `_DATABASE_NAME` and `_SSL` from the env files |
| `postgres.externalFunctions` | none | Functions that triggers call but another project deploys. Their invocations are recorded as `unrouted` instead of raising `ResourceNotFoundException` |
| `postgres.immediate` | `false` | Invoke inside the writing transaction, as RDS does, through `dblink` (see [Postgres triggers](#postgres-triggers)) |
| `extraQueues`, `extraBuckets` | none | Resources the manifest does not have, in its format |
| `guard.allow` | none | Production-guard rules to waive, by id; an unknown id is an error |
| `appEnvFile` | none | The env file the app reads: named in `localaws env`'s output, and checked on its own by `doctor` |
| `buildCommand`, `manifestCommand` | none | Suggested when a handler is missing or the manifest is stale |
| `doctor` | none | `{ "builds": [{ "name", "sources", "output", "fix" }], "manifestSources": [dirs] }`: what `localaws doctor` checks for staleness |

## Postgres triggers

On RDS, a trigger can call `aws_lambda.invoke(...)`. When `postgres` is
enabled, localaws installs a schema named `aws_lambda` with the same
function on the local database: the four overloads RDS documents (a function
name or `aws_commons.create_lambda_function_arn(...)`'s result, with a `json`
or `jsonb` payload) and the same result columns (`status_code`, `payload`,
`executed_version`, `log_result`). Each call becomes a row in
`localaws.lambda_invocations` plus a `NOTIFY`. localaws listens, runs the
function, and records the outcome on the row:
- `succeeded`, `failed` or `unrouted` (an external or disabled function).
  An invocation still running or waiting to retry when localaws stops (or
  left `running` by an earlier localaws) is marked `failed`: "localaws
  stopped before the invocation finished; it was not retried".
- the request id
- any error

As on RDS, a call that Lambda would reject raises an error, which aborts the
statement that fired the trigger:
- **A payload over Lambda's limit:** 1 MB (1,048,576 bytes) for an `Event`
  invocation, 6 MB (6,291,456 bytes) otherwise. The error names
  `RequestEntityTooLargeException`, the function and the payload's size.
- **A function that does not exist:** `ResourceNotFoundException: Function
  not found: <name>:<region>`. The functions that exist are the manifest's
  plus `postgres.externalFunctions`, which lists functions that triggers call
  but another project deploys. Calls to those are recorded as `unrouted` and
  never raise. A trigger may name a function the ways Lambda accepts (a
  name, a partial or full ARN, any of them with a qualifier) or without its
  environment suffix. localaws rewrites this list (`localaws.functions`)
  each time it installs the shim.
- **An argument Lambda or RDS refuses:** an `invocation_type` other than
  `RequestResponse`, `Event` or `DryRun` or a `log_type` other than `None`
  or `Tail` (both case-sensitive), or a `region` or `qualifier` that
  contradicts the function's ARN.

**When the function runs.** By default an invocation is delivered when the
writing transaction commits, and a rolled-back write invokes nothing. RDS
invokes inside the transaction instead. Set `postgres.immediate` to do the
same: the function can run before the write commits, and a rolled-back
write still invokes it. localaws then creates the `dblink` extension, and
the shim records each call over its own connection back to the database,
which commits independently of the write. That connection uses the writing
role, the local socket and no password, so:
- the writing role must be a superuser (`dblink` refuses a connection
  without a password for any other role)
- `pg_hba.conf` must trust (or peer-authenticate) local socket connections

The official `postgres` Docker image meets both for its `POSTGRES_USER`.
If localaws cannot create `dblink` or open that connection when it installs
the shim, it warns and delivers after the commit. If one call cannot open
it (say, a write by a role that is not a superuser), that call is delivered
after the commit with a `NOTICE`; the write still succeeds. Each call opens
a new connection, so a write that fires many triggers is slower.

`localaws db install` installs it without serving.

The shim installs only when every host of the connection string is in
`postgres.allowedHosts` (or a loopback address or socket), and never on a
database that has the real `aws_lambda` extension.

## Where it differs from AWS

- **Trigger timing.** RDS invokes the Lambda inside the writing transaction:
  a rolled-back write still fires, and the function can run before the
  commit. By default the invocation is delivered after the commit, and a
  rolled-back write does not fire. `postgres.immediate` behaves like RDS
  (see [Postgres triggers](#postgres-triggers) for what it needs).
- **Trigger results.** `aws_lambda.invoke` does not wait for the function:
  a `RequestResponse` call (RDS's default) returns what an `Event` call
  does, status 202 with no payload, so a trigger cannot read the function's
  response. The function still runs once as a synchronous invoke (up to
  6 MB, no retries); only `Event` calls are retried. A `DryRun` returns 204 and invokes nothing.
- **Retries.** Retry delays are shortened. Retry counts, receive counts and
  dead-letter redrive match AWS.
- **Concurrency.** One environment per function by default, so a function's
  events run one at a time.
- **Not emulated.** IAM and VPC networking. Other AWS services fail with the
  dummy credentials unless `awsCredentials` is `"inherit"`, or are recorded
  through `replay` with `sigv4`.
- **KMS.** Data encrypted by real KMS cannot be decrypted locally. Any key
  id or alias is accepted, where KMS answers `NotFoundException` for one
  that does not exist.
- **The fakes cover what Lambdas commonly call, not whole APIs.** SendGrid
  renders dynamic templates on its side, so the outbox shows a template's id
  and data rather than the finished email. Slack accepts any channel unless
  `slack.strict` is on.
- **S3.** Path-style only. A write to a bucket nobody declared creates it,
  where S3 would answer `NoSuchBucket`. There are no versions or ACLs, and
  tags are only counted (`x-amz-tagging-count`); requests for those
  sub-resources answer `NotImplemented`. Signatures are not checked, but a
  presigned URL's expiry is.

## Safety

- It listens on `127.0.0.1` only, and answers only requests addressed to a
  local name (a loopback address, `localhost`, `*.localhost` or
  `host.docker.internal`) whose `Origin`, if any, is local too, so a web page
  can't drive it or read it through DNS rebinding. POSTs to the internal API
  (`/_localaws/api`) must be `application/json`, and `reset` and
  `replay clear` need a component or `all`.
- **Production guard.** localaws refuses to start if any function's
  environment points at production. Each refusal names its rule; waive one
  with `guard.allow` only if you mean it.

  | Rule | Refuses |
  |---|---|
  | `database-not-local` | a `POSTGRES_HOST`, `PGHOST` or `DATABASE_URL` host outside `postgres.allowedHosts` |
  | `stripe-live-key` | an `sk_live_` or `rk_live_` value in any variable |
  | `checkout-live-key` | a `CKO_SECRET_KEY` that is not an `sk_sbox_` key |
  | `increase-production` | `INCREASE_API_URL` at api.increase.com, in the env or as a replay upstream |
  | `plaid-production` | `PLAID_API_URL` at production.*, in the env or as a replay upstream |
  | `persona-production-key` | a `persona_production_` value in a `PERSONA_*` variable |
  | `environment-prod` | `ENVIRONMENT=prod` |
- **No surprise replays.** Trigger invocations queued while localaws was not
  running are skipped if they are older than `postgres.pendingMaxAgeMinutes`
  (15), even when Postgres comes up after localaws. An interrupted
  invocation is never run again.

## Developing

```bash
./dev.sh test [-run X -v]  # go vet + tests (the Lambda tests start real Node processes)
./dev.sh build         # bin/localaws
./dev.sh serve --config ../my-project/tools/localaws/localaws.json
```

Go 1.25 and Node are needed; without Go, `dev.sh` builds in Docker and runs
the tests here. To try a change in a project, point its wrapper at your
build (e.g. `LOCALAWS_BIN=$PWD/bin/localaws`).

Releasing: push a `v*` tag. The release workflow builds the four binaries,
writes `checksums.txt`, and publishes them as a GitHub release.

| Path | |
|---|---|
| `main.go`, `cmd_*.go`, `doctor.go` | CLI |
| `internal/tui` | Terminal UI |
| `internal/server` | Wiring, request routing, function environments, dashboard |
| `internal/config` | `localaws.json` and the manifest |
| `internal/lambda` | Function environments, Runtime API, Invoke, function URLs (`bootstrap.cjs` is the Node side) |
| `internal/sqs`, `internal/esm` | Queues; SQS → Lambda polling |
| `internal/events`, `internal/schedule` | Rules, event patterns, cron/rate |
| `internal/s3`, `internal/kms`, `internal/secrets` | Object store, encryption, secrets |
| `internal/pgbridge` | Trigger shim (`shim.sql`) and the listener |
| `internal/sendgrid`, `internal/slack`, `internal/twilio`, `internal/push`, `internal/hooks` | Catchers, all writing to `internal/outbox` |
| `internal/stripe`, `internal/hubspot` | Stateful fakes |
| `internal/webhooks` | Signed webhooks into the local webhook functions |
| `internal/replay` | Partner API recording |
| `internal/state`, `internal/guard` | Persistence, production guard |
