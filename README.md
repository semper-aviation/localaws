# localaws

Runs a project's Node.js Lambdas on your machine with the services they talk
to, so a change can be tested end to end before it is deployed. Nothing it
catches leaves your machine: no email, Slack message, SMS, push notification
or webhook reaches a real person.

It is one Go binary. It does not use LocalStack and runs nothing in Docker.

| Piece | What localaws does |
|---|---|
| **Lambda** | Each function in the manifest, run by a Node process that speaks the Lambda Runtime API. Warm environments are reused, then recycled after a rebuild. The function's timeout is enforced. Failed async events are retried twice. Functions with a function URL get a local one (payload format 2.0). |
| **Postgres triggers** | A local database gets a stand-in for RDS's `aws_lambda.invoke`, so triggers that invoke Lambdas invoke the local functions. |
| **SQS** | Standard and FIFO queues (JSON protocol) with visibility timeouts, long polling, delays, deduplication and dead-letter redrive. Queues that feed a Lambda are polled the way its event source mapping polls them, including `ReportBatchItemFailures`. |
| **EventBridge** | `cron(...)` and `rate(...)` schedules (off by default; run one on demand). Rules with an event pattern receive S3 "Object Created" events from buckets that send them. |
| **S3** | Path-style S3 backed by plain files, with multipart uploads and presigned URLs. |
| **KMS** | Encrypt, Decrypt and GenerateDataKey under a key kept in the data directory. |
| **Secrets Manager** | `GetSecretValue` for the secrets in `localaws.json`. |
| **SendGrid** | Mail is caught; email validation always answers. |
| **Slack** | `chat.postMessage` is caught; `conversations.list` knows the configured channels plus every channel the code posts to. |
| **Twilio** | SMS is caught; Lookup v2 normalises numbers. Each message gets the "sent" and "delivered" status callbacks a Messaging Service would send. |
| **Push notifications** | Firebase Cloud Messaging sends are caught. A token starting with `invalid` fails like an expired one. |
| **Stripe** | PaymentIntents: create, confirm, capture, cancel. Each change sends the matching signed event to the configured webhook function. A confirmation token containing `decline` is declined; one containing `3ds` requires authentication. |
| **HubSpot** | An in-memory CRM: objects (single, batch, search), associations and property definitions. |
| **Outbound webhooks** | Any URL configured as a hook (`/_hooks/<name>`) is caught. You choose what each one answers, to test failure handling. |
| **Inbound webhooks** | `localaws webhook <provider>` sends a signed Stripe, Twilio, SendGrid, Persona, Checkout.com or Nylas webhook to the local function that receives it, so its signature check runs for real. |
| **Partner APIs** | HTTP APIs you list are recorded on first use and played back after that. |

State survives restarts (queues, captured messages, HubSpot, Stripe,
invocation history, S3, recordings) in the data directory. `localaws reset
[component]` forgets it.

## Install

Releases carry a binary for macOS and Linux on amd64 and arm64:

```bash
gh release download v0.1.0 --repo semper-aviation/localaws --pattern 'localaws_darwin_arm64.tar.gz' --output - | tar -xz localaws
```

A project usually pins a version with a small wrapper script that
downloads it on first use. To build from source instead, run `./dev.sh build`.
That uses a local Go toolchain if there is one, otherwise the `golang`
Docker image.

## What a project provides

- **`localaws.json`**: settings (below). localaws looks for it in the
  working directory and each parent, as `localaws.json` or
  `tools/localaws/localaws.json`; `--config <path>` overrides that.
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
localaws rerun <request-id>                      # run the same event again after a fix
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
localaws replay ls
localaws replay mode FLIGHTAWARE_API_URL replay  # offline: never call the real API

localaws sqs ls | peek <queue> | redrive <dlq>
localaws reset outbox                            # or sqs, hubspot, stripe, invocations, all
```

Function names may leave off the environment suffix
(`payment-notifications` for `payment-notifications-sandbox`).

## Function environments

Each function gets, in order (later wins):
1. the environment `localaws serve` was started in
2. the `envFiles`, read like the `dotenv` package reads them
3. the manifest's `environment` for the function
4. `envDefaults`, only for keys still empty
5. localaws's URLs: `serviceUrlEnv`, `hookUrlEnv`, `queueUrlEnv` and the replay proxies
6. `functionEnv`
7. `functionOverrides.<function>.env`
8. the region, the AWS endpoints and, unless `awsCredentials` is
   `"inherit"`, dummy AWS credentials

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
| `functionOverrides` | none | Per function: `{ "env": {...}, "disabled": true }` |
| `serviceUrlEnv` | none | Variable → fake: `sendgrid`, `slack`, `twilio`, `stripe`, `hubspot` or `push`. Set to that fake's URL for functions; printed by `localaws env` |
| `hookUrlEnv` | none | Variable → hook name. Set to `/_hooks/<name>`, which records each request and answers what `hooks` says |
| `queueUrlEnv` | none | Variable → queue name, for code that reads a queue URL from its environment |
| `hooks` | none | Per hook: `{ "status": 503, "body": {...} }` (default 200) |
| `replay` | none | Variable → `{ "mode", "upstream", "matchBody" }`. Modes: `auto` (play back, record what is missing), `replay`, `record`, `passthrough`. The upstream defaults to the variable's value in the env files |
| `webhooks` | none | Provider → `{ "function", "secretEnv", "urlEnv", "authorizationEnv" }`: the function that receives that provider's webhooks and the variables in its environment `localaws webhook` signs with. `urlEnv` (Twilio) holds the URL Twilio signs; `authorizationEnv` (Checkout.com) the `Authorization` header |
| `secrets` | none | Secret name → value (a string, or JSON that is sent as a string) |
| `slack.channels` | none | `[{ "name", "id" }]` that `conversations.list` reports up front |
| `hubspot` | lenient, no properties | `strict: true` answers 404 for updates to unknown objects; `properties` (keyed `"<objectType>/<name>"`) gives `getByName` its options |
| `twilio.autoStatusCallbacks` | `false` | Send the callbacks a Messaging Service would |
| `stripe.autoWebhooks` | `false` | Send the events Stripe would for each PaymentIntent change |
| `awsCredentials` | `"dummy"` | `"inherit"` passes your shell's AWS credentials through, for functions that call real AWS services such as Bedrock |
| `watch` | none | Directories whose changes restart warm functions (a rebuild) |
| `schedules` | off | `{ "enabled": true, "only": [functions] }`; same as `serve --schedules` |
| `asyncRetryDelaysSeconds` | `[5, 10]` | Lambda waits about 1 and 2 minutes |
| `sqsFailureVisibilitySeconds` | the queue's | How long a failed batch stays invisible; AWS uses the queue's visibility timeout |
| `functionConcurrency` | `1` | Environments per function, unless the manifest reserves fewer |
| `postgres` | on, local hosts | `{ "enabled", "url", "allowedHosts", "pendingMaxAgeMinutes" }`. Without `url`, connects with `POSTGRES_HOST`, `_PORT`, `_USERNAME`, `_PASSWORD`, `_DATABASE_NAME` and `_SSL` from the env files |
| `extraQueues`, `extraBuckets` | none | Resources the manifest does not have, in its format |
| `guard.allow` | none | Production-guard rules to waive, by id |
| `appEnvFile` | none | Named in `localaws env`'s output |
| `buildCommand`, `manifestCommand` | none | Suggested when a handler is missing or the manifest is stale |
| `doctor` | none | `{ "builds": [{ "name", "sources", "output", "fix" }], "manifestSources": [dirs] }`: what `localaws doctor` checks for staleness |

## Postgres triggers

On RDS, a trigger can call `aws_lambda.invoke(...)`. When `postgres` is
enabled, localaws installs a schema named `aws_lambda` with the same
function on the local database. Each call becomes a row in
`localaws.lambda_invocations` plus a `NOTIFY`. localaws listens, runs the
function, and records the outcome on the row:
- `succeeded`, `failed` or `unrouted` (no such function)
- the request id
- any error

`localaws db install` installs it without serving.

The shim installs only on a host in `postgres.allowedHosts` (or a loopback
address or socket), and never on a database that has the real `aws_lambda`
extension.

## Where it differs from AWS

- **Trigger timing.** RDS invokes the Lambda inside the writing transaction:
  a rolled-back write still fires, and the function can run before the
  commit. Locally the invocation is delivered after the commit, and a
  rolled-back write does not fire.
- **Retries.** Retry delays are shortened. Retry counts, receive counts and
  dead-letter redrive match AWS.
- **Concurrency.** One environment per function by default, so a function's
  events run one at a time.
- **Not emulated.** IAM and VPC networking. Other AWS services fail with the
  dummy credentials unless `awsCredentials` is `"inherit"`.
- **KMS.** Data encrypted by real KMS cannot be decrypted locally.
- **The fakes cover what Lambdas commonly call, not whole APIs.** SendGrid
  renders dynamic templates on its side, so the outbox shows a template's id
  and data rather than the finished email. Slack accepts any channel.
- **S3.** Path-style only. On a default macOS disk, bucket and object names
  are case-insensitive. There are no versions, ACLs or tags.

## Safety

- It listens on `127.0.0.1` only.
- **Production guard.** localaws refuses to start if any function's
  environment points at production. Each refusal names its rule; waive one
  with `guard.allow` only if you mean it.

  | Rule | Refuses |
  |---|---|
  | `database-not-local` | a `POSTGRES_HOST` outside `postgres.allowedHosts` |
  | `stripe-live-key` | an `sk_live_` or `rk_live_` value in any variable |
  | `checkout-live-key` | a `CKO_SECRET_KEY` that is not an `sk_sbox_` key |
  | `increase-production` | `INCREASE_API_URL` at api.increase.com |
  | `plaid-production` | `PLAID_API_URL` at production.* |
  | `persona-production-key` | a `persona_production_` value in a `PERSONA_*` variable |
  | `environment-prod` | `ENVIRONMENT=prod` |
- **No surprise replays.** Trigger invocations queued while localaws was not
  running are skipped if they are older than `postgres.pendingMaxAgeMinutes`
  (15).

## Developing

```bash
./dev.sh test          # go vet + tests (the Lambda tests start real Node processes)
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
