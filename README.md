# localaws

Runs a project's Node.js Lambdas on your machine with the services they talk
to, so a change can be tested end to end before it is deployed. Nothing it
catches leaves your machine: no email, Slack message, SMS, push notification
or webhook reaches a real person.

It is one Go binary. It does not use LocalStack and runs nothing in Docker.

| Piece | What localaws does |
|---|---|
| **Lambda** | Each function in the manifest, run by a Node process that speaks the Lambda Runtime API, in UTC unless its stack sets `TZ`, with Lambda's runtime variables. Warm environments are reused, then recycled after a rebuild or after waiting `idleEnvironmentMinutes` (10) for an event, and frozen between events as Lambda freezes them, so work a handler leaves running waits for the next event. The function's timeout is enforced, and so is Lambda's INIT limit (10 seconds plus the timeout; none while `--inspect` is on): a module that never finishes loading fails its event with `Sandbox.Timedout`. Handlers behave as the managed runtime does: nodejs22.x up to Node 22 (a plain function's return value is ignored, `callback` waits for the event loop to empty unless `callbackWaitsForEmptyEventLoop` is false, and an `async` handler whose promise can never settle fails with `Runtime.NodejsExit`), nodejs24.x from Node 24 (handlers are awaited; callback handlers are refused). Set `LOCALAWS_LAMBDA_RUNTIME=nodejs22.x` (or `nodejs24.x`) in a function's environment to choose regardless of the local Node. ES module handlers (`.mjs`, `"type": "module"`, top-level await) load with `import()`. Invoke refuses a payload that isn't JSON or is over Lambda's limit (6 MB, 1 MB for an `Event`). Failed async events are retried twice, keeping their request id. Functions with a function URL get a local one (payload format 2.0). |
| **Postgres triggers** | A local database gets a stand-in for RDS's `aws_lambda.invoke`, so triggers that invoke Lambdas invoke the local functions. |
| **SQS** | Standard and FIFO queues (JSON protocol) with visibility timeouts, long polling, delays, deduplication and dead-letter redrive (each message goes back to the queue it came from). A standard queue keeps a message group id, as fair queues do, and refuses a deduplication id. A send to a queue nobody declared fails with `QueueDoesNotExist`, and so does a whole batch call. A FIFO queue refuses a receipt handle that has expired or been replaced by a later receive, as SQS does; deduplication ids are kept for their five minutes across restarts. Requests are checked as SQS checks them: a message's size (1 MiB, attributes included), characters, attributes and group and deduplication ids; batch entry ids and a batch's 1 MiB total; the ranges of `MaxNumberOfMessages`, `WaitTimeSeconds`, `VisibilityTimeout` (12 hours from the receive at most) and `DelaySeconds`; and a second `PurgeQueue` within 60 seconds. Queues that feed a Lambda are polled the way its event source mapping polls them: a batch is cut at Lambda's 6 MB payload limit, a FIFO queue ignores the batching window, and with `ReportBatchItemFailures` an empty, missing or unknown `itemIdentifier` fails the whole batch. |
| **EventBridge** | `cron(...)` and `rate(...)` schedules (off by default; run one on demand), with EventBridge's syntax rules. Rules with an event pattern, using any of EventBridge's comparison operators, receive S3 "Object Created" and "Object Deleted" events from buckets that send them. A rule with both runs its schedule only when schedules are on. A FIFO queue target gets the rule's name as its message group and the event id as its deduplication id. |
| **S3** | S3 backed by plain files, path-style or virtual-hosted on localaws's own host (`<bucket>.localaws:4566`, as the AWS SDK addresses a bucket given `AWS_ENDPOINT_URL_S3`), with multipart uploads, conditional requests and presigned URLs, which expire. Keys are case-sensitive, even on a macOS disk that is not. Bucket names follow S3's naming rules. Objects are served with `Content-Security-Policy: sandbox`, so HTML stored there cannot run script against localaws. A request S3 would refuse fails the same way: a `Content-MD5` that does not match, a key over 1,024 bytes, user metadata over 2 KB, more than 10 tags, a multipart part other than the last under 5 MiB, or a part whose ETag does not match. |
| **KMS** | Encrypt, Decrypt and GenerateDataKey under a key kept in the data directory. Responses name the key by its key ARN, as KMS does; an alias stands for a key of its own. |
| **Secrets Manager** | `GetSecretValue` for the secrets in `localaws.json`, by name or ARN. Each secret has one version, `AWSCURRENT`. |
| **SendGrid** | Mail is caught once it passes the checks SendGrid documents: a `to` in every personalization and no address twice in one, at most 1,000 recipients, a subject unless there is a template, non-empty content with `text/plain` before `text/html`, at most 10 unique ASCII categories, `send_at` no more than 72 hours ahead, not both `reply_to` and `reply_to_list`, base64 attachments with a filename, and 30MB in all. Custom args keep their JSON types, as the live API does (its docs say strings only), and `localaws webhook sendgrid` reports each recipient with its own personalization's args and the fields SendGrid gives that event type. Email validation answers Invalid for a malformed address, a local part starting `invalid` or an `.invalid` domain, and Risky for a local part starting `risky`. |
| **Slack** | `chat.postMessage` (refusing blocks over Block Kit's limits and more than 100 attachments, and truncating text over 40,000 characters as Slack does) and `files.uploadV2` are caught; `conversations.list` pages through the configured channels plus every channel the code posts to. `slack.strict` answers `channel_not_found` for others. Uploads not completed within an hour are dropped. |
| **Twilio** | SMS is caught: a Messaging Service send with no `From` starts `accepted` (otherwise `queued`), a `To` Twilio can't route fails with 21211, and a body over 1,600 characters with 21617. Twilio's test `To` numbers fail as documented: +15005550001 (21211), +15005550002 (21612), +15005550003 (21408), +15005550004 (21610, unsubscribed) and +15005550009 (21614). Each message gets the status callbacks Twilio sends: `queued` (Messaging Service sends only), `sent`, `delivered`. Lookup v2 normalises and validates numbers for the US and Canada (and the rest of +1), GB, IE, FR, DE, ES, IT, NL, CH, AU, NZ, MX, BR, JP, IN, ZA and AE, national (with `CountryCode`) or E.164; other countries answer `INVALID_COUNTRY_CODE`. Status callbacks go to a message's own `StatusCallback` when it has one. |
| **Push notifications** | Firebase Cloud Messaging sends are caught, one outbox item per message. FCM's HTTP v1 API (`POST /_push/v1/projects/{project}/messages:send`, over HTTP/1.1 or HTTP/2) is what firebase-admin calls, with a Bearer token from the Google OAuth fake below: it sends to a `token`, `topic` or `condition` and answers `{name}`, or FCM's error envelope with its `FcmError` detail, which the SDK turns into its own error codes. As FCM does, it refuses (400 `INVALID_ARGUMENT`) a message with no target or more than one, a field the API doesn't have, a data value that is not a string, or a reserved data key (`from`, `message_type`, `google.*`, `gcm.notification.*`); `validate_only` checks a message without catching it. A token starting with `invalid` fails like an expired one (404 `UNREGISTERED`); `invalid-argument`, `mismatched`, `internal-error`, `unavailable` or `quota-exceeded` give `INVALID_ARGUMENT`, `SENDER_ID_MISMATCH`, `INTERNAL`, `UNAVAILABLE` (which the Admin SDK retries) or `QUOTA_EXCEEDED`. `POST /_push/send-multicast` still takes a whole MulticastMessage and answers what `sendEachForMulticast` returns: more than 500 tokens or a data value that is not a string fails the whole call, as the Admin SDK does, and a reserved data key fails every token. |
| **Google OAuth** | Google's token endpoint (`POST /_google-oauth/token`, also at `/o/oauth2/token` and `/oauth2/v4/token`, the paths the SDKs use on `accounts.google.com` and `www.googleapis.com`). A JWT bearer grant signed by localaws's dummy service account (see the `localaws:google-*` [markers](#function-environments)) gets an access token (`expires_in` 3599), or an ID token for a `target_audience`; the assertion is checked as Google checks it (RS256 signature, `aud`, `iat` and `exp` within an hour) and refused with `invalid_grant` or `invalid_scope`. Any other request, such as a real service account's assertion or a user's refresh token, is passed on unchanged to Google's own endpoint, so real credentials keep working. |
| **Nylas** | The Nylas v3 Email API: grants (with their scopes and status), folders, messages, threads and attachments, in Nylas's `{request_id, data, next_cursor}` envelopes, with its `{request_id, error: {type, message}}` errors (401 without a Bearer key, `grant.not_found`, `api.not_found_error`). Composing an email stores it and sends the signed `message.created` a real arrival would; the code's own sends (`POST …/messages/send`, idempotent) land in the Sent folder and are announced the same way, as the live service does it; what happens to a sent message afterwards (`message.opened`, `thread.replied`, `message.bounce_detected`, `message.send_failed`, `message.deleted`) is reported on request or, for a reply and a bounce, on its own. See [Inbound email](#inbound-email-nylas), [Outbound email](#outbound-email-nylas) and [After the send](#after-the-send-nylas). |
| **Stripe** | PaymentIntents: create, update (the fields Stripe documents; an unknown parameter fails), confirm, capture (in full or in part), cancel, refusing what Stripe refuses (empty parameters; an amount that is fractional, under $0.50 or over eight digits; a value outside an enumeration; `return_url` without `confirm=true` or not a URL; confirming with no payment method; capturing more than is held) and replaying requests that repeat an `Idempotency-Key` (a repeat while the first still runs gets 409). With no `capture_method` an intent captures asynchronously, Stripe's default. Each change sends the signed `payment_intent.*` and `charge.*` events Stripe would, each with the object as it was then and the request that caused it; canceling a hold refunds its charge. A confirmation token or payment method containing `insufficient_funds`, `lost_card`, `stolen_card`, `expired_card`, `incorrect_cvc`, `processing_error` or `decline` fails with that card error, as do Stripe's own test payment methods such as `pm_card_visa_chargeDeclined`; one containing `3ds` requires authentication, and one containing `processing` stays `processing` (a bank debit, with a pending charge) until the Events tab settles it. Stripe.js's real tokens can't say that, so `localaws stripe next <outcome>` picks the next confirmation's outcome instead. Refunds, disputes, a bank's answer and an expired hold come from the Events tab. |
| **HubSpot** | An in-memory CRM: objects (single, batch, search), v4 associations (labels, read from either side; batch create, read, archive and label archive) and property definitions. Reading or updating an object it has never seen creates it empty. A contact's email is unique (on create, update and upsert), values are checked against the property definitions you give it, and searches and batches are held to HubSpot's documented limits. As in HubSpot, creating a labelled association replaces the labels the pair had, archiving its unlabelled type removes the whole association, and archiving an object removes its associations. Records can be edited by hand ([Editing HubSpot by hand](#editing-hubspot-by-hand)), and `hubspot.sync` keeps the fake and the database's mirror tables in step both ways, as StackSync does ([HubSpot and the database](#hubspot-and-the-database)). |
| **Outbound webhooks** | Any URL configured as a hook (`/_hooks/<name>`) is caught. You choose what each one answers, to test failure handling; `hooks respond <name> 0` goes back to the configured answer. |
| **Inbound webhooks** | `localaws webhook <provider>` sends a signed Stripe, Twilio, SendGrid, Persona, Checkout.com, Nylas, DineUp or Plaid webhook to the local function (or, for Plaid, the local API route) that receives it, so its signature check runs for real. The Events tab simulates what happens outside your code and sends the webhooks it causes: see [External events](#external-events). |
| **Persona** | `GET /inquiries/{id}` and `GET /cases/{id}` (JSON:API, Persona's kebab-case keys, `attributes.fields["name-first"].value`) for the inquiries and cases the Events tab reported, so code that fetches what a webhook told it about sees the same person or business. A case includes its business inquiry and its control person's. `POST /inquiries` starts an inquiry (status `created`, the reference id from `meta.auto-create-account-reference-id` or `attributes.reference-id`, the fields given, a `meta.session-token`) that the Events tab can then move on; `POST /inquiries/{id}/resume` answers a new session token while it is `created` or `pending` and 409 after; `POST /inquiry-sessions/expire-all` answers an empty list. A request without a bearer token answers 401. |
| **Plaid** | `POST /webhook_verification_key/get` answers the ES256 key that signs the simulated webhooks' `Plaid-Verification` JWT; `POST /transfer/event/sync` returns the transfer events the Events tab queued, after `after_id`, `count` at a time. Both want `client_id` and `secret` (in the body or the `PLAID-CLIENT-ID`/`PLAID-SECRET` headers). |
| **Fragment** | Fragment's Billing API (invoices with line items, tags and version history; users; external accounts; transactions and their allocations; the searches) and the Ledger GraphQL queries and `reconcileTx`, behind its OAuth token endpoint, held to Fragment's published OpenAPI spec, the official SDK and the shapes of real sandbox invoices. Money arriving from outside, which a bank integration records, comes from the Fragment tab or `localaws fragment pay`: see [Fragment](#fragment-invoicing-and-ledger). |
| **Increase** | Increase's API: entities, accounts and their current and available balances, account numbers, account, ACH, wire and Real-Time Payments transfers with their holds and lifecycles, inbound wires, ACH and RTP, transactions and pending transactions, external accounts, routing numbers and cards, with Increase's idempotency keys, errors and sandbox simulations. Responses start from the example objects in Increase's published OpenAPI spec and requests are checked against its parameter schemas: see [Increase](#increase-banking). |
| **Checkout.com** | Checkout.com's unified payments API: Flow payment sessions and their submit and complete, payments by session, saved card (`source.type: id`), token or customer, held (`capture: false`) or captured, their captures (partial and `Final`), incremental authorizations (Estimated holds only), voids, refunds and actions, `GET /payments?reference=` and the `POST /payments/search` the holds reports page through, card tokens, instruments and customers, with `Cko-Idempotency-Key`, balances, `expires_on` and Checkout.com's error shapes. Outcomes follow the sandbox's amount rule (an amount ending 05, 12, 14, 51, 54, 59 or 62 is declined with that code), or a word in Flow's session data or the card's name (`insufficient_funds`, `20051`), or `/_localaws/api/checkout/next`. See [Checkout.com](#checkoutcom-card-payments). |
| **DineUp** | DineUp's catering API (`beta.dineup.com/api/v1`): flights (create, with a repeat answered 409 and the same flight; read; list by `external_references[]` in Laravel pages; update; cancel), `send-link`, eligibility with DineUp's documented reasons, and restaurants. A flight's orders, the amount DineUp counts as owed for them (`invoiced_amount`) and its `webhook_sequence` move from the console, which sends the signed delivery DineUp would. See [DineUp](#dineup-catering). |
| **Frankfurter** | Exchange rates (`api.frankfurter.dev`'s v1 API: `latest`, a date, `currencies`) from a table that never moves, so a converted price is the same on every run; the date follows the request. See [Exchange rates](#exchange-rates-frankfurter). |
| **OpenSearch** | An in-memory OpenSearch for an Amazon OpenSearch domain (`*.es.amazonaws.com`, SigV4 ignored): indexes created on first write, documents by id (`_doc`, `_create`), `_bulk` (index, create, update with `doc_as_upsert`, delete), `_search` and `_count` over `match_all`, `match`, `match_phrase`, `multi_match` (boosts, `fuzziness`, `operator`), `query_string` (wildcards, `field:term`, AND/OR/NOT), `term`, `terms`, `exists` and `bool`, with `size` and `from`. Scoring is simpler than BM25; another query type answers 400 naming it. See [OpenSearch](#opensearch). |
| **Traces** | OpenTelemetry trace exports over OTLP/HTTP, protobuf or JSON, gzip'd or not, as Better Stack's OpenTelemetry sources take them: each trace is kept as a tree of spans with every attribute and event, in the Traces tab and `localaws traces`. See [Traces](#traces-opentelemetry). |
| **Scenarios** | Named, parameterised sequences of SQL, invocations, queue messages, webhooks and local HTTP calls, for the events that reach a project without a webhook (a bank's service updating a payment, say): see [Scenarios](#scenarios). |
| **Partner APIs** | HTTP APIs you list are recorded on first use and played back after that, including AWS services such as Bedrock (re-signed with your credentials while recording). `localaws replay fail` scripts an outage. Throttles, timeouts, auth failures (401, 403, 407, 408, 429) and 5xx answers are passed on but never recorded. |

State survives restarts (queues, captured messages, HubSpot and the sync's
queue, Stripe, the Nylas mailboxes, Persona, Plaid, Fragment, Increase, Checkout.com, DineUp, traces, invocation history, S3,
recordings) in the data directory. `localaws reset [component]` forgets it,
whether or not localaws is running; it keeps the real upstreams localaws
remembered for recorded partner APIs.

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
  `LOCALAWS_OVERLAY` names more files (a path list, `:`-separated) merged
  onto it in order, for a workspace that runs a repository's config with its
  own changes: objects merge key by key, `null` removes a key, anything else
  (arrays included) replaces, and relative paths still resolve against
  `localaws.json`. Set it for both `localaws serve` and `localaws run`.
- **A manifest**: the functions, queues, event source mappings, rules and
  buckets. A CDK project can let localaws build it from the synth
  (`manifest.synth`); otherwise the project generates it from its
  infrastructure code. See [MANIFEST.md](MANIFEST.md).
- **Built handlers**: localaws runs compiled JavaScript; it does not build
  anything.
- **Nothing in the code**, with an `intercept` section: functions, and the
  app started with `localaws run`, have their outbound requests routed to the
  fakes by host name (see [Running your app under
  localaws](#running-your-app-under-localaws-no-code-changes)). Without it,
  the code needs a base-URL override for each non-AWS service it should
  fake: an environment variable that, when set, replaces the service's base
  URL, listed under `serviceUrlEnv` (the AWS SDK already reads
  `AWS_ENDPOINT_URL_<SERVICE>`).

[examples/](examples/) has a minimal config and manifest.

## Using it

```bash
localaws serve [--schedules] [--no-postgres]   # start it (foreground)
localaws env                                   # lines for the app's env file
localaws run -- <command>                      # or: run the app with them, no env-file or code changes
localaws doctor                                # check builds, env files, server, database
localaws manifest [--refresh]                  # build the manifest from the CDK synth now
```

`localaws env` prints:
- the AWS endpoint variables
- each fake's base URL
- the queue URLs
- the recorded partner APIs
- placeholders for keys the env files leave empty

Add those lines to the app's env file and restart the app; remove them to
talk to the real services again. Or start the app with `localaws run`,
which gives it the same variables without touching the env file.

There are three ways in, all backed by the same API:
- **`localaws tui`:** a terminal UI with invocations and their logs,
  functions, queues, schedules, the outbox, the Nylas inbox, HubSpot (with
  its sync), Stripe, the external events you can simulate, scenarios,
  Fragment, Increase, the traces the app exported, recordings, hooks and
  the hosts intercepted processes reached (Egress). Keys `1`–`9` and `0` pick the first ten tabs (Events
  is `9`, Scenarios `0`); tab and the arrow keys reach every tab; `?` lists
  the keys that work where you are.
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
localaws traces [--q text] [--errors]            # the traces the app exported, newest first
localaws traces show <trace id>                  # one trace as a tree of spans, with their attributes

localaws webhook stripe payment_intent.succeeded pi_…
localaws webhook twilio delivered SM…
localaws webhook sendgrid bounce                 # for the latest caught email
localaws webhook persona inquiry.completed --body @event.json
localaws webhook ls                              # what the Events tab can simulate, per provider
localaws webhook run stripe refund amount=500    # one of them; fields not given take the form's defaults
localaws hooks respond zapier 503                # make a hook's deliveries fail
localaws email send --to ops@yourcompany.test --from jane@example.com --subject Quote   # mail arrives (Nylas)
localaws scenario run ach-status transferId=ach_123 status=returned                     # see "Scenarios"

localaws hubspot ls deals
localaws hubspot new deals 123456 dealname="Example" dealstage=closedwon   # see "Editing HubSpot by hand"
localaws hubspot sync                            # HubSpot ↔ the hs_* tables: tables, failures, recent writes
localaws hubspot sync import | export            # load the tables into HubSpot, or write HubSpot to them
localaws dineup order tco1 status=delivered amount=64.13   # a flyer's order on the flight of that reference, and DineUp's webhook
localaws stripe ls
localaws stripe next insufficient_funds          # the next confirmation fails so, whatever its token
localaws replay ls
localaws replay mode FLIGHTAWARE_API_URL replay  # offline: never call the real API
localaws replay fail BEDROCK_RUNTIME_BASE_URL 429 3  # throttle the next three calls (SDKs retry twice)
localaws replay clear BEDROCK_RUNTIME_BASE_URL   # or all

localaws sqs ls | peek <queue> | redrive <dlq>
localaws reset outbox                            # or sqs, hubspot, stacksync, stripe, nylas, persona, plaid, fragment, increase, checkout, dineup, opensearch, traces, invocations, replay, hooks, s3, all
```

Function names may leave off the environment suffix
(`payment-notifications` for `payment-notifications-sandbox`).

The CLI and TUI check that the server on the port is this checkout's (by
its data directory); another checkout's server can be read but not changed.
`rerun` and `schedule run` exit non-zero when the function fails.

### Editing HubSpot by hand

The HubSpot tab (TUI and dashboard) and `localaws hubspot` let you act as a
HubSpot user: create a record, edit its properties, associate it with other
records and archive it. Edits take the same path as the code's own HubSpot API
calls, with the same checks (enumeration options, numbers, unique contact
emails), so anything that watches the fake sees them as HubSpot changes: with
`hubspot.sync` on, they reach the mirror tables as a user's edit in HubSpot
reaches them through StackSync.

- **Create:** pick a type (the ones the fake holds, the ones `localaws.json`
  names, or any other). The form starts with the type's `hubspot.properties`
  and their options. An id is optional: give one to match a record the local
  database already points at.
- **Edit:** an empty value clears a property, as HubSpot does (it stores `""`).
- **Associate:** pick the other record's type, find it by id or by text in
  any property (a name, an email, a deal name), then the association type:
  unlabelled, a label configured for the pair, or any id or label. Labels add
  to the ones the pair has. A record shows each association's types as read
  from it and, after a slash, as read back from the other record; the TUI's
  `f` (the dashboard's id button) opens the other record.
- **Archive** removes the record's associations too. HubSpot's API has no
  restore, so neither has localaws.

In the TUI's HubSpot tab: `n` new, `e` edit, `a` associate, `u` unassociate,
`f` follow an association, `x` archive, `k` next type, and `s` the sync's
view (`I` import, `E` export; see [HubSpot and the database](#hubspot-and-the-database)).

```bash
localaws hubspot new deals 123 dealname="TEB to PBI" dealstage=closedwon
localaws hubspot set deals 123 amount=42000 closedate=          # closedate= clears it
localaws hubspot associate deals 123 companies 456 Primary      # an id or a label; none: unlabelled
localaws hubspot unassociate deals 123 companies 456 Primary    # none: the whole association
localaws hubspot links deals 123                                # both directions, with labels
localaws hubspot ls contacts jane                               # search
localaws hubspot archive deals 123
localaws hubspot schema                                         # types, properties, association types
```

`localaws hubspot put` still seeds a record without those checks.

### Inbound email (Nylas)

The Nylas fake holds mailboxes (grants) and their mail. Point the code's
Nylas base URL at it with `serviceUrlEnv` (`"NYLAS_API_URI": "nylas"`, which
becomes `http://127.0.0.1:4566/_nylas`); any Bearer key is accepted. To have
mail arrive, compose it from the TUI's **Inbox** tab (`c`), the dashboard's
**Inbox** tab, or the CLI:

```bash
localaws email send --to ops@yourcompany.test --from "Jane <jane@example.com>" \
  --subject "Quote TEB-MIA" --body @body.txt --attach itinerary.pdf
localaws email send --reply-to <message id> --body "and a stop in ORL"          # a follow-up in the thread
localaws email send --reply-to <message id> --folder SENT --body "quote attached" # the mailbox's own reply
localaws email ls [inbox] | show <id> | grants
localaws email read <id>                       # mark it read and send message.updated
localaws email webhook <id> [message.created]  # send its notification again
localaws email webhook <id> message.opened     # or what happened to it since; see After the send
localaws webhook nylas message.updated <id>    # the same, through the generic command
localaws email grant <id|email> invalid|valid|delete   # a grant expires, is re-authenticated or deleted
localaws email fail 429 2                      # what the code's next sends meet; see Outbound email
```

Each message is stored under its mailbox's grant, then a `message.created`
notification (Nylas's CloudEvents envelope, with the message as
`data.object`) is signed with `X-Nylas-Signature` (hex HMAC-SHA256 of the
body, keyed with `webhooks.nylas.secretEnv`) and posted to
`webhooks.nylas.function`. What the function answered, and its invocation,
are shown and kept on the message; the notification is also in the outbox
as a `webhook`. Everything the code then asks the API for is answered from
the stored message: `GET /v3/grants/{grant}` (by id or email), its
`folders` (paged with `limit`, `page_token` and `next_cursor`), `messages`
(filtered by `from`, `to`, `cc`, `bcc`, `any_email`, `subject`, `thread_id`,
`in`, `unread`, `starred`, `has_attachment`, `received_before` and
`received_after`), `messages/{id}` (`PUT` changes `unread`, `starred` or
`folders` and sends `message.updated`; `DELETE` moves it to the trash),
`threads`, and `attachments/{id}` and `attachments/{id}/download?message_id=`.

- A mailbox not in `nylas.grants` gets a grant the first time mail is sent
  to it (or, for SENT and DRAFT, from it), with a Google grant's default
  scopes.
- `--folder SPAM` (Gmail's name; `Junk` finds the folder on any provider)
  is mail the provider filed as junk, as a new outlook.com mailbox did with
  its first message from Gmail. The notification's `folders` says so, so a
  whitelist of monitored folders can be tested.
- The `subject` filter of `messages` answers nothing on a Microsoft grant,
  as the live service did even for an exact subject; list by
  `received_after` and match the subject in code.
- A folder move (`PUT … {"folders"}`) keeps the message id, as Gmail and
  Microsoft Graph do (only an `exchange` grant re-ids, and the fake has
  none).
- A Google mailbox (the default) has Gmail's folder ids, `INBOX`, `SENT`,
  `DRAFT`, `TRASH` and `SPAM`, each with its attribute (`\Inbox`, `\Sent`,
  `\Drafts`, `\Trash`, `\Junk`). Microsoft and IMAP mailboxes get opaque
  folder ids, as there, so code has to find Sent by its attribute.
- A plain-text body becomes simple HTML; the snippet is the text's first 200
  characters. `--html` sends the body as it is.
- `--delay s` holds the notification back (the message is there at once),
  `--read-after s` marks the message read later and sends `message.updated`,
  `--truncated` sends `message.created.truncated` without the body, and
  `--no-webhook` only stores the message.
- Without `webhooks.nylas`, mail is stored and the reason no notification
  went out is shown on the message.

### Outbound email (Nylas)

The code's own sends go through the same fake. `POST
/v3/grants/{grant}/messages/send` takes JSON (up to 3 MB) or
`multipart/form-data` (a `message` part holding the JSON and a part per
file, up to 25 MB) and answers `{request_id, data}` with the message as
stored in the grant's Sent folder: the `id` and `thread_id` the mailbox then
shows, `folders` naming Sent, the `metadata` the send carried, and, with
`?fields=include_basic_headers`, the `Message-ID`, `In-Reply-To` and
`References` headers (`include_headers` adds the custom ones;
`GET messages/{id}` takes the same parameter). The `Message-ID` is shaped
like the provider's (`<…@mail.gmail.com>`, `<…@….prod.outlook.com>`). What
Nylas, Gmail and Microsoft Graph did on 2026-10-26 against a Gmail and an
outlook.com grant (the table in
[issue #4](https://github.com/semper-aviation/localaws/issues/4)) is what
the fake does:

- `reply_to_message_id` puts the message in the target's thread and sets
  `In-Reply-To` and `References` to its `Message-ID`. On a Microsoft grant a
  reply whose subject differs from the target's, ignoring `Re:`, is accepted
  but starts a new conversation (a new `thread_id`), as Outlook does; on
  Google it stays in the thread. An id that cannot be a message id is
  `400 api.provider_error` in the provider's words (`Invalid id value` on
  Google, `Id is malformed.` on Microsoft); a well-formed id the grant does
  not hold is `404 api.not_found_error`.
- A grant without a send scope answers `403 api.insufficient_scopes`
  (Google sends with `gmail.send`, `gmail.compose` or `gmail.modify`;
  Microsoft needs `Mail.Send` and `Mail.ReadWrite`, or `.Shared`), an
  invalid one `401`. `tracking_options` is refused with `400`, as a trial
  application refuses it, unless the grant's application tracks (see
  [After the send](#after-the-send-nylas)); `to` is required; `send_at` is
  not supported.
- `Idempotency-Key` is kept for an hour per grant. The same key with the
  same message (compared once parsed, so a re-encoded multipart body is the
  same message) replays the first answer, status and body alike, with
  `Idempotent-Response: true` and no second message; a different message is
  `409 api.invalid_idempotent_request`; while the first request is still
  running it is `409 api.concurrent_idempotent_request`. A 429 or a 5xx is
  cached against the key too, as Nylas caches a settled answer. A key over
  256 characters is `400 api.invalid_idempotency_key`.
- About 2 s after the send (`nylas.send.copyDelaySeconds`) the Sent copy's
  `message.created` is signed and posted as inbound mail is, with the copy's
  `folders` and `metadata` (a notification carries no headers), then a
  `message.updated` when `nylas.send.copyUpdated` is on, as the copy moving
  from the Outbox to Sent sometimes produces. A send takes
  `nylas.send.latencySeconds` to answer (1.5 s, what the live service took;
  6 s with an attachment), so the UI's timing is realistic; set both to 0
  in tests.
- The copy, its metadata, headers and deliveries show in the Inbox tab and
  `localaws email show`.

What the code's next sends meet is a knob, from the Events tab (**Fail the
next sends**, **Send timing**) or the CLI:

```bash
localaws email fail 429 2 --retry-after 30   # the next two sends: 429 with Retry-After, nothing sent
localaws email fail 504                      # a 504 (or 500, 502) that sends nothing and is cached against the key
localaws email fail hang --hang 160          # the mail goes out and its copy is announced; the answer waits 160 s
localaws email fail drop                     # the mail goes out, then the connection closes without an answer
localaws email fail off                      # back to normal; `localaws email fail` alone shows the knobs
```

A dropped connection reaches a Node client as a socket error, not
`ECONNREFUSED`: only nothing listening refuses a connection, so point
`NYLAS_API_URI` at a closed port for that case.

Grants carry the scopes they consented to (`nylas.grants[].scope`, by
default what an operator sign-in asks for) and a `grant_status`. A grant can
expire or be deleted, from the Events tab (**A grant expires**, **A grant is
deleted**) or the CLI, which also sends the `grant.expired`, `grant.updated`
or `grant.deleted` notification Nylas sends:

```bash
localaws email grant grant_localaws_operator invalid   # GET /v3/grants/{id} says invalid; its mailbox answers 401
localaws email grant grant_localaws_operator valid     # re-authenticated; also brings a deleted configured grant back
localaws email grant grant_localaws_operator delete    # grant.not_found from then on, its mail gone
```

### After the send (Nylas)

Nylas goes on reporting about a message once it is sent. The fake builds
those notifications as Nylas documents them (the
[notification reference](https://developer.nylas.com/docs/reference/notifications/),
read 2026-11-25) for a message it holds, signs them as the others, and keeps
each on the message with the function's answer:

```bash
localaws email webhook <id> message.opened [ip=203.0.113.9 userAgent=Outlook]
localaws email webhook <id> thread.replied [reply=<message id>]
localaws email webhook <id> message.bounce_detected [address=a@b.test reason="Mailbox full" code=552 type=mailbox_unavailable]
localaws email webhook <id> message.send_failed [reason="Could not authenticate" statusCode=401]
localaws email webhook <id> message.deleted
```

The same through `POST /_localaws/api/nylas/messages/<id>/webhook` with
`{"event", "fields": {…}}`, the Events tab's **A sent message is opened,
replied to, bounced, failed or deleted** (`localaws webhook run nylas report
message=<id> event=message.opened`), and `localaws webhook nylas <event> <id>`.

| Event | Payload | Sent on its own |
|---|---|---|
| `message.opened` | From `/com/nylas/tracking`, the grant on `data`: `message_id`, `label`, `message_data.count`, `timestamp` and `recents` (the last 10 opens: `opened_id`, `timestamp`, `ip`, `user_agent`). Each one is the next open, with the next `opened_id` | never: nothing opens mail here |
| `thread.replied` | The reply's `message_id`, the tracked message as `root_message_id`, `reply_to_message_id` (the message the reply's `In-Reply-To` names, else the tracked one), `thread_id`, `reply_data.count`, `from_self`, `label` | when a reply is stored (`localaws email send --reply-to <id>`, the Inbox tab) in the thread of a message sent with `tracking_options.thread_replies` |
| `message.bounce_detected` | From `/nylas/send`: `bounce_reason`, `bounce_date`, `bounced_addresses`, `type`, `code` (a string, as documented) and `origin` with the message's `id`, recipients, subject and its `Message-ID` as both `mime_id` (documented) and `mimeId` (what Nylas's mock payload of 2026-11-05 held) | after the Sent copy's `message.created`, when a recipient is at a domain under `.invalid`, which can never receive mail |
| `message.send_failed` | The message as `data.object`, with `data.reason` and `data.error` (`type`, `message`, `status_code`) | never: Nylas sends it for scheduled sends, which the fake does not take |
| `message.deleted` | Only `data.object.grant_id`, `id` and `object` (and `metadata` when set). The message stays in the mailbox | never: the API's `DELETE` moves a message to the trash |

**Applications.** Every notification names the Nylas application of its
grant in `data.application_id`, and a project may run more than one: Goodwin
keeps its operators' mailboxes in one application and its brokers' in
another, each with its own webhook and secret. List the others in
`nylas.applications` and say which grants are theirs:

```jsonc
"nylas": {
  "applications": {
    "app-broker": { "function": "nylas-app-webhook-callback", "secretEnv": "NYLAS_APPS", "tracking": true }
  },
  "grants": [{ "grantId": "grant-broker", "email": "broker@brokerage.test", "applicationId": "app-broker" }]
}
```

- Notifications about that application's grants and their mail (these five,
  and `message.created`, `message.updated` and `grant.*` too) go to its
  `function`, signed with `secretEnv`'s value in that function's
  environment; without a `function` they go to `webhooks.nylas`.
- A secret variable that holds JSON keyed by application id
  (`{"app-broker": {"webhookSecret": "…"}}`, as one callback serving several
  applications keeps its secrets) gives that application's `webhookSecret`.
- `tracking: true` lets its grants send with `tracking_options` (`opens`,
  `links`, `thread_replies`, `label`), kept with the message for the
  notifications above. Other applications, the default one included unless
  it is listed, refuse them as a trial application does.

Not covered: `message.link_clicked`; the non-delivery report itself, which a
real mailbox also receives as mail (so a bounce has no `message_id`); a
`thread.replied` for a reply the code sends through the API.

Not confirmed live, and worth a run of Goodwin's `nylas-send-spike.ts`
when it matters: the `error.message` wording of the two 409s and of the
`401 api.authentication_error` an invalid grant's mailbox answers, the 404
for a well-formed unknown `reply_to_message_id`, the 413 for an oversized
body, and the bodies of the 502 and 504 knobs.

### External events

The **Events** tab (key `9` in the TUI, the dashboard's Events tab, and
`localaws webhook ls` / `run` in the CLI) lists every provider in
`localaws.json`'s `webhooks` section with the things that happen outside
your code that it can simulate. Each opens a form whose choices come from
what the fakes hold (a PaymentIntent, a caught mail or SMS, an inquiry sent
before); sending changes the fake where there is one, signs and posts the
webhooks the provider would send, in its order, and shows each answer with a
link to the invocation it started. The per-item keys (Stripe's `w`, the
outbox's `t` and `e`) still work.

| Provider | Events |
|---|---|
| Stripe | **Refund** a captured payment, in full or in part, as from the Dashboard: `charge.refunded`, `refund.created`, then `charge.refund.updated` and `refund.updated` as its acquirer reference number arrives. A disputed or fully refunded charge is refused, as Stripe refuses it. **Dispute** a charge: `charge.dispute.created`, `charge.dispute.funds_withdrawn` (the amount and the $15 fee); **decide** it: won is `charge.dispute.updated` (under review), `charge.dispute.closed`, `charge.dispute.funds_reinstated`; lost is `charge.dispute.closed`. **Settle** a `processing` debit: `charge.succeeded` and `payment_intent.succeeded` (or `amount_capturable_updated` for a manual capture), or `charge.failed` and `payment_intent.payment_failed` with the bank's failure code. **Expire a hold**: `charge.expired` and `payment_intent.canceled` with `cancellation_reason: automatic`. These are sent whether or not `stripe.autoWebhooks` is on, after any events the API is still delivering. |
| Twilio | Status callbacks for a caught SMS, as a sequence: `sent → delivered`, `queued → sent → delivered`, `sent → undelivered`, `queued → failed` or any list, with the `ErrorCode` (30001–30008) that `failed` and `undelivered` report. |
| SendGrid | Any Event Webhook type (`processed`, `delivered`, `deferred`, `bounce`, `dropped`, `open`, `click`, `spamreport`, `unsubscribe`, `group_unsubscribe`) for a caught mail, for every recipient or one, with that type's fields (a bounce's `type` and `bounce_classification`, a click's `url`, a group unsubscribe's `asm_group_id`). Each recipient has its own `sg_message_id`, the same on every event about it, as SendGrid sends each recipient its own message. |
| Persona | An inquiry (KYC) or case (KYB) reaching a status: `inquiry.created`, `.started`, `.completed`, `.approved`, `.declined`, `.expired`, `.failed`, `.marked-for-review`; `case.created` or `case.status-updated`. The body has camelCase keys by default (the inflection a webhook can be set to; kebab and snake are options), the reference id your app gave Persona, and `updatedAt` (now unless given). A case's webhook includes the business's inquiry, carrying the reference id, and its control person's. The person's and business's details (name, birthdate, address, SSN, EIN…) take fake-but-valid defaults, and the Persona fake serves the same record to `GET /inquiries/{id}` and `/cases/{id}`. Moving a known inquiry or case on keeps its values. |
| Checkout.com | A payment event (`payment_approved`, `payment_pending`, `payment_declined`, `payment_captured`, `payment_capture_declined`, `payment_refunded`, `payment_refund_declined`, `payment_voided`, `payment_void_declined`, `payment_expired`, `payment_canceled`) with `data.id` (`pay_…`), amount, currency, `response_code` and `response_summary` (a decline's code is a choice), `processed_on`, `metadata` (one field per `metadataFields` name, plus any JSON), balances and `_links`. Later events for the same payment keep its id and metadata and refuse to capture or refund more than it has. |
| Nylas | **Receive an email**: the mail is stored in the local Nylas (the mailbox's grant is made if it is new; in reply to a stored message it joins that thread), then `message.created` is sent, as the Inbox tab's compose does (which also takes attachments and delays). **Notify** about a stored message: `message.created`, `message.updated` or `message.created.truncated`. **A sent message is opened, replied to, bounced, failed or deleted**: `message.opened`, `thread.replied`, `message.bounce_detected`, `message.send_failed` or `message.deleted` about a stored message, to its application's function (see [After the send](#after-the-send-nylas)). **A grant expires** or **is deleted**: the grant goes `invalid` or away, and `grant.expired` or `grant.deleted` is sent from `/nylas/system`. **Fail the next sends** and **Send timing** set what the code's `POST …/messages/send` meets (see [Outbound email](#outbound-email-nylas)) and send nothing. A notification that cannot be sent is kept on the message. |
| DineUp | **A flyer's order is placed or moves on**: an order is added to a flight the code made (or one is changed: its status, amount, who pays), then `order.created` or `order.updated` is sent with the flight, its orders, the `invoiced_amount` they come to and the delivery's `sequence`. **Send a delivery about a flight** as it is, with its next sequence, or with a sequence and an amount of your own to send one late, twice or wrong. **Ping**: DineUp's test delivery, with no flight. Each is signed `DineUp-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256 of "<t>.<body>">` and names itself in `DineUp-Delivery`. |
| Plaid | A transfer's status (`pending`, `posted`, `settled`, `funds_available`, `failed`, `returned`, `cancelled`, with an ACH return code for the last ones): queued for `/transfer/event/sync` with the next `event_id`, then announced with `TRANSFER_EVENTS_UPDATE`, signed with a `Plaid-Verification` JWT whose key the Plaid fake serves. |

Every provider but Twilio also has **Send a webhook with my own body**,
signed like the others. The API behind the three is `GET /_localaws/api/events`
(the catalog, with each form's fields and choices) and
`POST /_localaws/api/events/send` with `{"provider", "action", "fields"}`; a
scenario's `webhook` step takes the same request.

### Increase (banking)

Map Increase's hosts to the fake (`"api.increase.com": "increase"`,
`"sandbox.increase.com": "increase"`), or name the variable that holds its
base URL in `serviceUrlEnv`, and the SDK and raw HTTP clients talk to it
unchanged. Any bearer key works; a request without one answers 401
`invalid_api_key_error`. The **Increase** tab (dashboard and TUI) and
`localaws increase` list the accounts with their balances and the transfers.

Every response starts from the example object Increase publishes for its
type, so each field the SDK types promise is there, and every request is
checked against Increase's parameter schema (a missing, mistyped,
out-of-range or unknown-enum field is a 400 `invalid_parameters_error` with
its `errors` list). Ids look like the sandbox's (`sandbox_account_…`,
`sandbox_transaction_…`), timestamps are to the second, and lists answer
`{data, next_cursor}` newest first, filtered by `account_id`,
`idempotency_key`, `status.in`, `category.in` and `created_at.*` in the
dotted or bracketed form the SDKs send.

Money moves as Increase's guides describe it:

| | What happens |
|---|---|
| Balances | Current is every transaction; available is current less what pending transactions hold. `?at_time=` answers an earlier balance |
| Account transfer | Complete at once: a negative `account_transfer_intention` transaction on the source and a positive one on the destination. With `require_approval` it waits (`pending_approval`), holding the money, until approved or canceled |
| ACH | A credit holds its amount (`pending_submission`) until it settles (`simulations/ach_transfers/{id}/settle`): the hold completes and an `ach_transfer_intention` posts; a return gives the money back. A debit pulls money in when it settles |
| Wire | The money leaves when it is made (`wire_transfer_intention`), then the wire completes |
| Real-Time Payments | Held, then completes (`real_time_payments_transfer_acknowledgement`) or is rejected, which releases the hold. A destination whose routing number lacks RTP is refused |
| Inbound wire, ACH, RTP | `simulations/inbound_*` (or the tab's **Money arrives**, `localaws increase arrive`) credits an account through one of its account numbers; an inactive account number, a closed account or a blocked ACH debit declines it. An accepted inbound wire can be reversed |
| Insufficient funds | A transfer the available balance can't cover is refused when it is made: 409 `invalid_operation_error`, "There's an insufficient balance in the account." |
| Idempotency-Key | The same key and request answer the first object again with `Idempotent-Replayed: true`, moving nothing; the same key with another request is 409 `idempotency_key_already_used_error` naming its `resource_id`. The key is kept on the object |

Wires and RTP transfers complete on their own after
`increase.autoCompleteSeconds`; ACH waits for the settle and return
simulations, as the sandbox's do (the tab has **Settle** and **Return**).
`/_localaws/api/increase/seed` opens accounts (as `increase.accounts`
describes them) for a scenario, `/_localaws/api/increase/inbound` makes
money arrive, `/_localaws/api/increase/fund` adds sample funds, and
`/_localaws/api/increase/api/<path>` is the API without a key.

### Checkout.com (card payments)

Map Checkout.com's hosts to the fake (`"*.api.sandbox.checkout.com": "checkout"`;
the SDK prefixes the merchant subdomain) and give the code sandbox-shaped
keys: the Node SDK checks `sk_sbox_` and `pk_sbox_` plus 27 base32
characters, and any such key is accepted. A public key may only make card
tokens, as with the real service.

A session's submit authorizes the card for the session's amount and terms
(`capture`, `authorization_type`), and the payment carries the session's
reference, customer and metadata, with metadata keys in snake_case as
Checkout.com returns them (`proposalId` comes back `proposal_id`). Holds
expire seven days after authorization (`expires_on`);
`/_localaws/api/checkout/expire` moves an expiry. Balances follow the
actions: a `Final` or full capture releases the rest, a void needs an
uncaptured hold, a refund needs a capture.

Flow itself runs Checkout.com's hosted script in the browser and is not
faked, so a browser cannot finish a card payment against the fake; a test
stands in for it by submitting the session with words that pick the outcome
and the card (`amex`, `mastercard`, otherwise a Visa ending 4242).
`/_localaws/api/checkout/token` makes a card token (`{card, outcome}`) for
the vaulting calls, `/_localaws/api/checkout` lists the payments, and
`/_localaws/api/checkout/api/<path>` is the API without a key. Not covered:
3-D Secure, and the webhooks the real service sends on its own (`localaws
webhook cko` sends them).

### DineUp (catering)

Map DineUp's host to the fake (`"beta.dineup.com": "dineup"` in
`intercept.hosts`), or name the variable that holds its base URL in
`serviceUrlEnv` (`"DINEUP_API_BASE_URL": "dineup"`, which becomes
`http://127.0.0.1:4566/_dineup/api/v1`). Any `X-API-Key` is accepted; a
request without one answers 401. Answers are DineUp's `{data}` envelope,
Laravel pages (`{data, meta: {current_page, last_page, per_page, total}}`)
and `{message, errors}` for a refusal, with the keys Goodwin's client reads
(its `IDineUpApi.ts`) and the others its tests show.

| Request | Answer |
|---|---|
| `POST /flights` | 201 with the flight: its `id`, `status` (`open` once it has a departure airport, a date and a delivery address, else `pending` with what is `missing`), `links` (`link`, `join_link`, `tracking_url`), `restaurants`, `orders`. A live flight with the same `external_reference` answers 409 with that flight and makes nothing; a cancel frees the reference |
| `GET /flights/{id}`, `PATCH /flights/{id}` | The flight; a PATCH changes only the keys sent (`null` clears one), and `{"status": "cancelled"}` cancels the flight and its unfinished orders, for good, repeatably |
| `GET /flights?external_references[]=…` (or `ids[]`) | The flights with one of them, 25 a page unless `per_page` (100 at most), each with `external_reference`, `order_count`, `orders`, `invoiced_amount` and `webhook_sequence`. More than 100 references is 422 |
| `POST /flights/{id}/send-link` | `{sent: true}`; 422 without a coordinator e-mail, 429 after 10 in an hour. No mail is sent |
| `GET /eligibility` | `eligible` with `reasons`: `unknown_airport` (a code that is not ICAO or IATA, or `ZZZZ`), `no_catering` (`KXYZ`, and airports turned off), `delivery_address_not_found`, `departure_too_soon` (less than 24 hours from now); `earliest_departure` (now plus 24 hours) and `order_by` (24 hours before the departure) |
| `GET /restaurants?airport=` | Two restaurants at an airport with catering, none elsewhere |

A write is refused with 422 and the fault under its field for an airport
DineUp does not know, an `aircraft_class` that is not one of its four, a
`flight_date` without its `flight_time` (or the other way round), and a
delivery address it cannot find: one that names `Nowhere`, here.
Dates and times are taken as UTC, where DineUp reads them on the departure
airport's clock.

Nothing orders food here, so the flyers' and the caterer's part comes from
the **Events** tab or the CLI:

```bash
localaws dineup                                  # the flights, what each owes, its sequence and orders
localaws dineup order tco1                       # a flyer orders: upcoming, $64.13, paid by the broker
localaws dineup order tco1 order=9001 status=delivered amount=70.00   # that order is delivered, for more
localaws dineup order tco1 paidBy=flyer noWebhook=true                # another, with its delivery lost
localaws dineup webhook tco1 flight.updated      # a delivery about the flight as it is
localaws dineup webhook tco1 sequence=1 invoicedAmount=10.00          # one that arrives late, with an old amount
localaws dineup ping                             # DineUp's test delivery
localaws dineup airport KTEB off                 # no catering at KTEB until `on`
```

A flight is named by its DineUp id or by the `external_reference` the code
gave it (the newest flight that has it). `invoiced_amount` is always what
the orders come to, by the charge contract Goodwin shares with DineUp: the
orders the broker pays, once confirmed (`upcoming`, `in_transit`,
`delivered`, `delivery_failed`, `returned`), and never a `pending`,
`submitted` or `cancelled` one. `catering_status` is rolled up from the
orders the same way (`awaiting_details`, `awaiting_orders`, `scheduled`,
`in_transit`, `complete`, `needs_attention`, `cancelled`).

Each delivery is `{id, event, occurred_at, sequence, subject, changed,
flight}`, the flight as `GET /flights` lists it, and takes the flight's next
`webhook_sequence`; a change made with `noWebhook=true` moves the sequence
on too, as a delivery DineUp planned and lost would, so a later read of
`GET /flights` shows a newer amount. It goes to `webhooks.dineup.function`,
signed with `secretEnv`'s value there. `GET /_localaws/api/dineup` lists the
flights and `POST /_localaws/api/dineup/airports` (`{"code", "catered"}`)
turns an airport's catering off or on; the orders and deliveries are Events
actions (`POST /_localaws/api/events/send` with `{"provider": "dineup",
"action": "order" | "deliver" | "ping", "fields"}`), so a scenario's
`webhook` step runs them too.

Not covered: the API's own changes send no delivery (send one with
`localaws dineup webhook`), `awaiting_payment`, menus and the flyers' pages
behind the links, and a per-airport clock.

### OpenSearch

Map the domain's host to the fake (`"*.es.amazonaws.com": "opensearch"` in
`intercept.hosts`) and an `@opensearch-project/opensearch` client signed with
SigV4 reaches it unchanged; the signature is not checked. Indexes start
empty, are kept with the rest of the state and are emptied by
`localaws reset opensearch`. Fill one from a script with `_bulk`, the same
request the live domain takes:

```bash
curl -s -XPOST localhost:4566/_opensearch/_bulk -H 'Content-Type: application/x-ndjson' --data-binary @brokers.ndjson
curl -s localhost:4566/_localaws/api/opensearch   # {"indexes":{"brokers":3}}
```

Text is split into lowercase words. A query word equal to a word of the
field scores 1; one that starts a word scores 0.5 when the field named is a
subfield the document does not have (`name.autocomplete`, read from `name`)
or the term ends in `*`; one within the edit distance `fuzziness` allows
(`AUTO`: none up to 2 letters, 1 up to 5, 2 after) scores 0.7. A field's
boost multiplies its score and `multi_match` keeps the best field. A
`query_string` wildcard is matched against each word, the whole value and
the value with its punctuation dropped, so `(212) 555*` and `555-01*` find a
phone however it is written. Hits are ordered by score, then by the order
the documents were written, and `size` defaults to 10 as it does live.

### Exchange rates (Frankfurter)

Map Frankfurter's host to the fake (`"api.frankfurter.dev": "frankfurter"`
in `intercept.hosts`), or name the variable that holds its base URL in
`serviceUrlEnv` (`"FX_RATES_API_URL": "frankfurter"`, which becomes
`http://127.0.0.1:4566/_frankfurter/v1`), and rates stop changing from day
to day and need no network. No key is needed, as with the live service.

`GET /v1/latest?base=USD&symbols=GBP,EUR` answers
`{"amount":1.0,"base":"USD","date":"2026-11-25","rates":{"EUR":0.91449,"GBP":0.76571}}`:
units of each currency per one of the base, from the table the live service
published on 2026-11-25 for the ECB's 30 currencies against USD. Every other
pair is derived from that table (`rate = perUSD[symbol] ÷ perUSD[base]`,
times `amount`), with the decimals the live service keeps for a value's
size (18341, 1345.4, 63.61, 1.5221, 0.83082).

- `base` (or `from`) defaults to EUR and `symbols` (or `to`) to every other
  currency; codes are read in any case.
- `date` is today in UTC for `latest` and the day asked for with
  `/v1/2026-10-29`; a Saturday or Sunday answers the Friday before, as the
  live service does (the ECB publishes on working days). The rates are the
  same whatever the date.
- `/v1/currencies` lists the codes with their names.
- Refusals are the live service's: an unknown base, or symbols none of which
  is a currency, is 404 `{"message":"not found"}` (an unknown symbol among
  known ones is left out of `rates`); symbols naming only the base is 422
  `bad currency pair`; an amount that is not a number 422 `invalid amount`;
  a date that is none 422 `invalid date`; a date before 1999-01-04 or after
  today 404.

Not covered: time series (`/v1/2026-01-01..2026-01-31`), public holidays
(only weekends move the date), and the hour the ECB publishes (before it,
the live `latest` is still the day before's).

### Fragment (invoicing and ledger)

Map Fragment's hosts to the fake (`"*.fragment.dev": "fragment"` in
`intercept.hosts`) and the code's Fragment clients talk to it unchanged: the
OAuth token endpoint (`/oauth2/token`, client credentials, Basic auth or a
form), the Billing API under `/billing` and the Ledger's `/graphql`. Any
client id and secret get a token; requests without one answer 401
`{"message":"Unauthorized"}`. The **Fragment** tab (dashboard and TUI) and
`localaws fragment` list the invoices, what each party still owes, the
transactions and the ledger entries.

**Billing.** Invoices are created under the caller's `invoice_id`; their
line items, invoice and line-item tags change through `PATCH` with
`current_invoice_version`, and every successful update adds a version that
`/invoices/{id}/history` keeps. Transactions are found by Fragment id or
`external_id`, carry signed amounts (money in is positive) and are allocated
to invoices on create or update; `/transactions/allocations/search` is the
only place allocation ids appear, as in Fragment. Invoices answer with
`users`, `balances` and `payments` computed from line items (expected) and
allocations (actual): `net = payins − payouts`, `remaining = expected −
actual`, USD first, and a party's `id` and `external_id` are both its
external id while a payment's user carries Fragment's id. Searches implement
the documented filters (tags with `*` and `?`, users, transaction tags,
created and modified ranges, `status: open`, `user_tag_and_balance` with
`not_any`), with cursor paging that `open` and `user_tag_and_balance` turn
off. What the fake refuses, and how:

| Request | Answer |
|---|---|
| An unknown invoice, transaction, user, line item, allocation or external account | 404 |
| A duplicate `invoice_id`, transaction `external_id` or account | 409; a duplicate user's is `User with external_id <id> already exists` |
| A stale `current_invoice_version` or `current_transaction_version` | 409 (the SDK retries 409 twice before giving up, as it does against Fragment) |
| A tag key over 50 characters, a value over 200 or empty, `#`, `/` or `:` in either; `create` of a key that exists, `update` of one that doesn't | 400 |
| More than 25 line-item operations in one update | 400 `line_items create/update/delete combined may not exceed 25 operations` |
| More than 10 distinct users on an invoice | 400 `Invoice has too many distinct users. You can have up to 10 distinct users. Found N.` |
| An allocation for a user with no line item of its type and currency | 400 `No matching line item found on invoice for user <id> with type <type> and currency <code>` |
| Allocations above the transaction's amount; any allocation update on an invoice where a party has been paid out more than expected | 400 |

Errors use the spec's `{"error", "code"}` body. Ids, timestamps and
`modified` follow real invoices: versions start at 1, `modified` starts at
`created` and moves when a payment is allocated (the version does not), and
`posted` is echoed as it was sent.

**Money arriving.** A bank integration, not your code, records a wire, ACH
or RTP payment that lands: **Payment arrives** in the Fragment tab (`p` in
the TUI), `localaws fragment pay <account> <dollars>`, or
`POST /_localaws/api/fragment/payins`. It books a positive transaction on the
account (made if missing) tagged with its `payment_method` and any tags you
give, under a sandbox Increase id (`sandbox_inbound_wire_transfer_…`), and
allocates it to `--invoice` for `--user` or leaves it unallocated, which is
how an unrecognised payment looks. `POST /_localaws/api/fragment/seed` creates
users, accounts, invoices and transactions in the API's own create shapes,
skipping what already exists, so a scenario can stand in for the system that
creates invoices and run again; `/_localaws/api/fragment/billing/<path>` is
the Billing API without a token (`localaws fragment api GET /invoices/…`).

**Ledger.** The fake answers the ledger queries by what they ask for
(`ledgerAccount` with `balance`, `ownBalance`, `childBalance` and
`childLedgerAccounts`; `ledgerEntryGroups` with their `balances` and
`ledgerEntries`; `ledgerEntries`), with the group, balance and entry filters
(`equalTo`, `in`, path `matches` with `*` for one segment, `ownBalance`
comparisons, `tag`, `ledgerEntry` by ik, `posted`) and connection paging.
An account nothing has posted to answers a `Not found` error. `reconcileTx`
posts the entry type its document names, from `fragment.ledger`'s schema,
templated from its parameters; reconciling the same transaction again
returns the first entry with `isIkReplay`, and a missing type or parameter
is a `BadRequestError`. `localaws fragment entry <type> key=value…` posts the
entries other systems write (a wire received, a contract signed), so the
screens that read them have data.

### Traces (OpenTelemetry)

Map the host the app's trace exporter sends to onto the fake, and the spans
it exports are kept instead of reaching the vendor. For Better Stack, whose
ingesting hosts all end in `betterstackdata.com`:

```jsonc
"intercept": { "hosts": { "*.betterstackdata.com": "traces" } }
```

An SDK that takes a base URL (`OTEL_EXPORTER_OTLP_ENDPOINT`) can be pointed
at the fake with `serviceUrlEnv` instead; it appends `/v1/traces` itself.

The fake takes `POST /v1/traces` in both of OTLP/HTTP's encodings
(`application/x-protobuf` and `application/json`, with or without gzip) and
answers as Better Stack does: 200 with an empty `ExportTraceServiceResponse`
for protobuf and `{}` for JSON, and 401 `{"message":"Unauthorized"}` without
a bearer token (any token is accepted). A request over 10 MiB compressed
answers 413, a body that does not decode or a span with an invalid trace or
span id 400, and logs and metrics (`/v1/logs`, `/v1/metrics`) 404: only
traces are kept. An exporter's retry of a batch replaces the spans it already
sent rather than doubling them.

The **Traces** tab (dashboard and TUI) lists the traces newest first, with
the root span's name, the service, the duration, the span count, errors and
the HTTP status. Opening one shows its spans as a tree on a timeline, and
each span's attributes, events and resource; it fills in as late spans
arrive. `localaws traces` lists them (`--q` matches any span's name or the
trace id, `--service`, `--errors`), and `localaws traces show <trace id>`
prints one. The newest `traces.maxTraces` traces are kept (500 by default),
and at most 5,000 spans of each.

An outbound span records the URL the code asked for when the request goes
through `http` or `https` (OpenTelemetry's instrumentation wraps the
intercept): `https://api.sendgrid.com/v3/mail/send`, as in production. Two
kinds show localaws's own address instead: a `fetch` call, because the
intercept rewrites its URL before undici's instrumentation sees it, and a
service whose base URL `serviceUrlEnv` or `AWS_ENDPOINT_URL_*` sets.

When the app's logger writes the active span's `trace_id` on each line (as
OpenTelemetry's pino and winston instrumentations do), a log line leads to
its trace here as it does in the vendor's UI.

## Running your app under localaws (no code changes)

```bash
localaws serve                       # in one terminal
localaws run -- yarn api:start:watch # in another: the app, as you start it now
```

`localaws run [--] <command…>` starts the command with every variable
`localaws env` prints, dummy AWS credentials (unless `awsCredentials` is
`"inherit"`), and `NODE_OPTIONS` extended with `--require
<dataDir>/runtime/intercept.cjs`, so every Node process it starts (yarn, a
watcher and the app it restarts) loads the intercept preload. Its output and
input are the command's, Ctrl-C and `kill` reach it, and `localaws run` exits
with its status. It refuses to start while localaws is not running, or when
the localaws on the port belongs to another checkout. Nothing needs adding to
the app's env file: `localaws run` replaces appending `localaws env` to it.

### Intercept

With an `intercept` section, the preload routes the process's outbound HTTP
by host name: `http`/`https` `request` and `get`, `fetch`, and `http2.connect`
(ES module imports included). A host mapped to a fake goes to that fake over
plain HTTP on localaws (HTTP/2 without TLS for `http2`), whatever agent,
TLS options or keep-alive the SDK set up, so code keeps its real base URLs:

```jsonc
"intercept": {
  "unknown": "warn",                       // allow | warn (the default) | block
  "hosts": {
    "api.sendgrid.com": "sendgrid",
    "*.twilio.com": "twilio",              // api., lookups., with an edge and region too
    "hooks.zapier.com": "hook:zapier",     // a hook in hooks or hookUrlEnv
    "api.partner.example": "replay:partner",
    "www.googleapis.com/oauth2/": "google-oauth", // only paths under /oauth2/
    "api.segment.io": "block",
    "status.example.com": "allow"          // the real network, on purpose
  },
  "rewriteResponses": [{ "from": "https://${PUBLIC_IMAGE_BUCKET_NAME}.s3.us-east-2.amazonaws.com/" }]
}
```

- **Hosts** are exact (`api.stripe.com`) or patterns: `*.twilio.com` matches
  any subdomain, `*` elsewhere one label (`bedrock-runtime.*.amazonaws.com`).
  Matching ignores case and a trailing dot; an exact host wins over a pattern.
  A `/path` after the host limits the rule to paths under it.
- **Targets**: a fake (`sendgrid`, `slack`, `twilio`, `stripe`, `hubspot`,
  `push`, `nylas`, `persona`, `plaid`, `fragment`, `increase`, `checkout`, `dineup`, `frankfurter`, `opensearch`, `traces`, `google-oauth`, `s3`), `hook:<name>`,
  `replay:<service>`, `allow` or `block`. Every target is checked when
  localaws.json is loaded.
- **AWS**: SQS, S3 (path-style and `<bucket>.s3.<region>.amazonaws.com`;
  `<bucket>.<url's host>` on url's port too, with or without an intercept section),
  KMS, Secrets Manager, Lambda and EventBridge (`PutEvents`) hosts go to
  localaws even when the SDK was given a real endpoint or a real queue URL;
  a queue is found by its name, whatever account or region the URL names.
  `"aws": false` turns that off. Any other AWS host follows `unknown`.
- **Replay** entries may be named services with `hosts` instead of an env
  var, e.g. `"replay": {"bedrock": {"upstream": "https://bedrock-runtime.us-east-2.amazonaws.com", "sigv4": "bedrock", "hosts": ["bedrock-runtime.*.amazonaws.com"]}}`:
  the AI SDK's own Bedrock calls are then recorded and played back, and
  `localaws replay fail bedrock 429` reaches them. Env-var entries work as before.
- **Unknown hosts**: `allow` lets them out; `warn` lets them out and prints
  one line per host; `block` fails the request as a refused connection
  (`ECONNREFUSED`, `fetch failed`) whose message names the host and
  `intercept.unknown`.
- **Fail closed**: a client that opens TLS itself (an npm `undici`, say)
  to a host that goes to a fake, or is blocked, gets a connection error from
  `tls.connect` rather than reaching the network. A client that follows
  redirects itself (axios) makes a new, routed request; one `fetch` follows
  internally to a routed or blocked host fails at `tls.connect` the same way.
- **Visible**: every request the preload sends to localaws, and every
  allow, warn or block, shows in `localaws egress`, the dashboard's and TUI's
  Egress tab, `/_localaws/api/egress`, `/_localaws/api/status` and
  `localaws doctor` (which flags hosts reached under `warn` and blocked ones).

**Firebase** needs no wrapper: map FCM and Google's token endpoint, and
give the function localaws's dummy service account (the `localaws:google-*`
[markers](#function-environments)) where it reads its own. firebase-admin
then sends over HTTP/2 to the push fake and gets its token from the Google
OAuth fake; a real service account's token requests are still passed on to
Google.

```jsonc
"intercept": { "hosts": {
  "fcm.googleapis.com": "push",
  "accounts.google.com": "google-oauth",
  "oauth2.googleapis.com": "google-oauth"
} },
"functionEnv": {
  "FIREBASE_PROJECT_ID": "localaws:google-project-id",
  "FIREBASE_CLIENT_EMAIL": "localaws:google-client-email",
  "FIREBASE_PRIVATE_KEY": "localaws:google-private-key-escaped"
}
```

Functions get the same preload (`--require`, next to the runtime's
bootstrap) whenever `intercept` is configured, with their own variables kept
as described below. `serviceUrlEnv` and `AWS_ENDPOINT_URL_*` keep working
for code that reads a base URL from its environment.

### dotenv

An app that calls `dotenv.config({ override: true })` would put the real
queue URLs and keys from its env file back over localaws's. The preload
wraps dotenv's `config`, `configDotenv` and `populate` (whether loaded with
`require`, `import` or `-r dotenv/config`) and sets localaws's variables
again after each call, removing `AWS_PROFILE` and the other credential
variables when credentials are dummy. Variables localaws does not set keep
the env file's values. Code that parses an env file itself and assigns
`process.env` is not covered.

### Images

`rewriteResponses` rewrites URL prefixes in the bodies of HTTP responses
the process serves (JSON, HTML, text, XML; not compressed or binary ones):
image URLs the API returns then point at local S3. `from` and `to` may name
variables as `${VAR}` (read from the process's environment, after dotenv);
a rule whose variables are unset stays off. Without `to`, a bucket URL
becomes that bucket on localaws (`http://127.0.0.1:4566/<bucket>/`).
Content-Length is fixed; a response with `Content-Encoding` is left as it is.

So rows copied from another environment still show their images, `s3.fallback`
maps a bucket to its public URL: `"s3": {"fallback": {"${PUBLIC_IMAGE_BUCKET_NAME}": "https://${PUBLIC_IMAGE_BUCKET_NAME}.s3.us-east-2.amazonaws.com"}}`.
A GET or HEAD of a key the bucket lacks locally answers a 302 to the public
URL for a browser, and the object itself for server code (a request the
preload routed, or one an SDK signed), since those don't follow a redirect
to another host. Writes and existing keys stay local.

A page on another local origin (`http://localhost:3000`) can show
`<img src="http://127.0.0.1:4566/<bucket>/<key>">` (served with the object's
Content-Type), and `fetch`, XHR and presigned uploads from it get CORS
headers; pages on other sites are still refused.

### What it can't intercept

- Processes that don't load the preload: anything not started under
  `localaws run` (or as a function), a child process started with its own
  environment that drops `NODE_OPTIONS`, and programs that aren't Node.
- Native addons and raw sockets: a gRPC native binding, `net.connect`
  to a host (plain TCP, e.g. a database driver, is never routed). TLS opened
  directly is blocked for routed hosts but never routed.
- An HTTP client constructed as `new http.ClientRequest(…)`, or an npm
  `undici` with its own dispatcher (its TLS connections to routed hosts fail).
- Response rewriting covers `http.ServerResponse` (Express, Koa, Fastify);
  not HTTP/2 servers or compressed bodies. URLs the browser sends back to the
  app stay local URLs.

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
| `localaws:google-project-id` | The dummy Google service account's project (`localaws`) |
| `localaws:google-client-email` | Its client email (`localaws@localaws.iam.gserviceaccount.com`) |
| `localaws:google-private-key` | Its private key, PEM (an RSA key made on first use and kept in the data directory) |
| `localaws:google-private-key-escaped` | The same key on one line, newlines written `\n`, for code that does `.replace(/\\n/g, '\n')` |
| `localaws:google-service-account` | Its whole JSON key file, for `GOOGLE_APPLICATION_CREDENTIALS`-style code that takes the JSON |

## Configuration

`localaws.json` allows `//` comment lines. Unknown keys are an error.
Paths in `manifest`, `repoRoot` and `dataDir` are relative to the file.
Paths in `envFiles`, `watch` and `doctor` are relative to `repoRoot`.

| Key | Default | |
|---|---|---|
| `port` | `4566` | Listens on `127.0.0.1` only, HTTP/1.1 and HTTP/2 without TLS (prior knowledge) on the same port |
| `listen` | `127.0.0.1` | The address it binds. `0.0.0.0` lets other containers reach it: see [In Docker Compose](#in-docker-compose). `LOCALAWS_LISTEN` overrides it |
| `url` | `http://127.0.0.1:<port>` | How code and the CLI reach it: AWS endpoints, queue URLs, the intercept preload. Its host is accepted as a local name. `LOCALAWS_URL` overrides it |
| `localHosts` | none | Other host names that count as this machine when posting webhooks (a Compose service such as `api`). `LOCALAWS_LOCAL_HOSTS`, comma-separated, adds to them |
| `manifest` | (required) | A manifest file ([MANIFEST.md](MANIFEST.md)), or `{ "synth": {...} }` to build it from the CDK synth: see [The manifest from a CDK synth](#the-manifest-from-a-cdk-synth) |
| `repoRoot` | `../..` | Handler paths in the manifest are relative to it |
| `dataDir` | `.data` | Saved state; keep it out of version control |
| `accountId`, `region` | `000000000000`, `us-east-2` | Used in ARNs and queue URLs |
| `node`, `nodeArgs` | `node`, none | How each function's process is started |
| `envFiles` | none | Variables every function gets |
| `envDefaults` | none | Applied only where the env files leave a key empty: placeholder keys the code refuses to start without |
| `functionEnv` | none | Applied to every function after its own environment; `null` unsets |
| `functionOverrides` | none | Per function (with or without the environment suffix; a name that matches no function is an error): `{ "env": {...}, "disabled": true, "awsCredentials": "inherit" }` |
| `serviceUrlEnv` | none | Variable → fake: `sendgrid`, `slack`, `twilio`, `stripe`, `hubspot`, `push`, `nylas`, `persona`, `plaid`, `fragment`, `increase`, `checkout`, `dineup`, `frankfurter`, `opensearch`, `traces`, `google-oauth` or `s3`. Set to that fake's URL for functions; printed by `localaws env`. A variable can't also be in `replay` |
| `hookUrlEnv` | none | Variable → hook name. Set to `/_hooks/<name>`, which records each request and answers what `hooks` says |
| `queueUrlEnv` | none | Variable → queue name, for code that reads a queue URL from its environment |
| `hooks` | none | Per hook: `{ "status": 503, "body": {...} }` (status 200-599, default 200) |
| `replay` | none | Variable → `{ "mode", "upstream", "matchBody", "sigv4" }`. Modes: `auto` (play back, record what is missing), `replay`, `record`, `passthrough`; anything else is an error. A mode changed at runtime survives restarts until this file changes that variable's mode. The upstream defaults to the variable's value in the env files. `sigv4` names an AWS service to sign for (e.g. `"bedrock"`): the caller's signature is dropped and the request re-signed with the credentials localaws runs with, which only recording needs |
| `webhooks` | none | Provider → `{ "function", "secretEnv", "urlEnv", "authorizationEnv", "url", "metadataFields" }`: the function that receives that provider's webhooks and the variables in its environment `localaws webhook` signs with. `urlEnv` (Twilio) holds the URL Twilio signs, for messages without their own `StatusCallback`; `authorizationEnv` (Checkout.com) the `Authorization` header. Plaid's webhooks reach an API route, not a function: `url` is its local URL, or `urlEnv` a variable the env files or the environment set to it (it wins over `url` when set), and only a URL on this machine (or a `localHosts` name) is accepted. `metadataFields` (Checkout.com) are the metadata keys the Events form asks for |
| `secrets` | none | Secret name → value (a string, or JSON that is sent as a string). A `manifest.synth` command reads them too |
| `fragment.users` | none | `[{ "externalId", "tags": {key: value} }]`: users the Fragment workspace holds before the code runs (the parties it never creates itself). Added at start when missing; a reset keeps them |
| `fragment.accounts` | none | `[{ "externalId", "name" }]`: external accounts the workspace starts with |
| `fragment.ledger.schema` | none | A Fragment schema file (JSON, `//` comments allowed), relative to localaws.json: its `ledgerEntries.types` are what `reconcileTx` and `localaws fragment entry` post |
| `fragment.ledger.entryTypes` | none | Entry types in the same format (`{ "type", "typeVersion", "lines": [{ "key", "account": {"path"}, "amount", "currency": {"code"}, "tx": {"externalId"} }], "groups", "tags" }`), added to the schema file's or replacing one with the same type and version. Paths, amounts and values are `{{parameter}}` templates; an amount may add and subtract |
| `fragment.ledger.accounts` | none | Ledger account paths that exist before anything posts to them |
| `increase.programs`, `increase.entities` | none | `[{ "id", "name" }]` (entities also `"structure"`, default `corporation`): what accounts are opened in and for. Every id here may name variables (`"${INCREASE_PROGRAM_ID}"`), read from the env files, `envDefaults` and the shell; an empty or unset one is made up. Without programs one is made |
| `increase.accounts` | none | `[{ "id", "name", "entityId", "programId", "balance", "accountNumbers": [{ "id", "name", "accountNumber" }] }]`: accounts that exist before the code runs, `balance` cents of sample funds when first opened |
| `increase.externalAccounts` | none | `[{ "id", "description", "accountNumber", "routingNumber" }]` |
| `increase.routingNumbers` | none | Routing number → `{ "name", "ach", "rtp", "wire" }` (a rail left out is supported). Other numbers with a valid checksum are "LOCALAWS TEST BANK", supporting every rail; Increase's sandbox `790000051` supports none and `790000064` ACH and wires only |
| `increase.idPrefix`, `increase.autoCompleteSeconds` | `sandbox_`, `2` | What every made-up id starts with, as Increase's sandbox ids do; how long a wire or RTP transfer takes to complete on its own (0 leaves it to the simulations) |
| `traces.maxTraces` | `500` | How many traces the Traces tab keeps; the ones added to least recently go first |
| `slack.channels` | none | `[{ "name", "id", "member", "archived" }]` that `conversations.list` reports up front; `member: false` answers `not_in_channel`, `archived: true` answers `is_archived` |
| `slack.strict` | `false` | Answer `channel_not_found` for channels not listed, instead of adding them. Configured channels keep their flags across restarts |
| `hubspot.strict` | `false` | Answer 404 (207 in a batch) for reads and updates of unknown objects instead of creating them empty |
| `hubspot.properties` | none | Keyed `"<objectType>/<name>"`: `{ "label", "type", "fieldType", "options" }`. `getByName` serves them, and writes are refused as HubSpot would: a value missing from an enumeration's options, or a `number` that is not one. Search filters match an `enumeration` case-sensitively |
| `hubspot.associationTypes` | contacts, companies, deals | Keyed `"<fromType>/<toType>"`: `{ "defaultTypeId", "inverseDefaultTypeId", "labels" }`, the unlabelled type every association between the two carries and its id read from the other side, and the pair's labelled types, `[{ "typeId", "inverseTypeId", "label", "inverseLabel" }]` (HubSpot gives each direction of a label its own id). Built in between contacts, companies and deals |
| `hubspot.associationLabels` | `Primary` | Association type id → label. A label's id read from the other side stays the same |
| `hubspot.sync` | off | Keep HubSpot and the database's mirror tables in step, as StackSync does; `tables: "hs_"` finds the tables by StackSync's naming: see [HubSpot and the database](#hubspot-and-the-database) |
| `nylas.grants` | none | Mailboxes the Nylas fake starts with: `[{ "grantId", "email", "name", "provider", "scope", "grantStatus", "applicationId" }]`, provider `google` (default), `microsoft` or `imap`. `applicationId` is the application the grant belongs to (`nylas.applicationId` by default, else a key of `nylas.applications`). `scope` is what the mailbox consented to, as Nylas lists it (a bare `gmail.send` or `Mail.Send` gets the provider's prefix); left out, a Google grant gets readonly, modify, send, compose and labels and a Microsoft one `Mail.Read`, `Mail.ReadWrite` and `Mail.Send`; `[]` gives none. `grantStatus` is `valid` (default) or `invalid`. Others are created when mail is first sent to them |
| `nylas.send` | live timings | `{ "latencySeconds": 1.5, "attachmentLatencySeconds": 6, "copyDelaySeconds": 2, "copyUpdated": false }`: how long `POST …/messages/send` takes to answer, how long after it the Sent copy's `message.created` follows, and whether a `message.updated` follows that; see [Outbound email](#outbound-email-nylas) |
| `nylas.applicationId` | `localaws` | The `data.application_id` of Nylas notifications about a grant with no `applicationId` of its own |
| `nylas.applications` | none | Application id → `{ "function", "secretEnv", "tracking" }`: the function that gets the notifications about that application's grants (else `webhooks.nylas`), the variable in its environment that signs them (the secret itself, or JSON keyed by application id holding `webhookSecret`), and whether its sends may carry `tracking_options`; see [After the send](#after-the-send-nylas) |
| `twilio.autoStatusCallbacks` | `false` | Send the status callbacks Twilio would for a delivered message |
| `stripe.autoWebhooks` | `false` | Send the events Stripe would for each PaymentIntent and charge change |
| `awsCredentials` | `"dummy"` | `"inherit"` passes your shell's AWS credentials through, for functions that call real AWS services; `functionOverrides` can set it per function |
| `freezeIdleFunctions` | `true` | Freeze an environment between events, as Lambda does; `false` keeps it running, e.g. for a debugger |
| `idleEnvironmentMinutes` | `10` | Recycle a warm environment that has waited this long for an event, as Lambda reclaims idle ones: each is a Node process holding its memory, frozen or not, and the next event cold-starts. `0` keeps environments until the code changes or localaws stops |
| `watch` | none | Directories whose changes restart warm functions (a rebuild) |
| `schedules` | off | `{ "enabled": true, "only": [functions] }`; same as `serve --schedules` |
| `asyncRetryDelaysSeconds` | `[5, 10]` | Lambda waits about 1 and 2 minutes |
| `sqsFailureVisibilitySeconds` | the queue's | How long a failed batch stays invisible; AWS uses the queue's visibility timeout |
| `functionConcurrency` | `1` | Environments per function, unless the manifest reserves fewer |
| `postgres` | on, local hosts | `{ "enabled", "url", "allowedHosts", "pendingMaxAgeMinutes", "externalFunctions", "immediate" }`. `LOCALAWS_POSTGRES_URL` overrides `url`. Without either, connects with `POSTGRES_HOST`, `_PORT`, `_USERNAME`, `_PASSWORD`, `_DATABASE_NAME` and `_SSL` from the env files |
| `postgres.externalFunctions` | none | Functions that triggers call but another project deploys. Their invocations are recorded as `unrouted` instead of raising `ResourceNotFoundException` |
| `postgres.immediate` | `false` | Invoke inside the writing transaction, as RDS does, through `dblink` (see [Postgres triggers](#postgres-triggers)) |
| `scenarios` | none | Named, parameterised sequences of steps run from the TUI, the dashboard or `localaws scenario run` (see [Scenarios](#scenarios)): an object of scenarios by name, or a directory or glob of JSON files with one scenario each; checked when the file is loaded |
| `extraQueues`, `extraBuckets` | none | Resources the manifest does not have, in its format |
| `guard.allow` | none | Production-guard rules to waive, by id; an unknown id is an error |
| `appEnvFile` | none | The env file the app reads: named in `localaws env`'s output, and checked on its own by `doctor` |
| `buildCommand`, `manifestCommand` | none | Suggested when a handler is missing or the manifest file is stale (`manifestCommand` is an error with `manifest.synth`, which builds it itself) |
| `doctor` | none | `{ "builds": [{ "name", "sources", "output", "fix" }], "manifestSources": [dirs] }`: what `localaws doctor` checks for staleness. With `manifest.synth`, `manifestSources` is also what decides when the manifest is rebuilt |
| `intercept` | off | `{ "hosts", "unknown", "aws", "rewriteResponses" }`: route outbound HTTP by host name in functions and under `localaws run` (see [Running your app under localaws](#running-your-app-under-localaws-no-code-changes)) |
| `replay.<name>.hosts` | none | Host patterns routed to that replay service (needs `intercept` and an `upstream`); such an entry is not an env var |
| `s3.fallback` | none | Bucket → its public URL: reads of keys missing locally go there (see [Images](#images)) |

### The manifest from a CDK synth

Instead of generating and committing a manifest, a CDK project can have
localaws build it from the synthesized CloudFormation:

```jsonc
"manifest": {
  "synth": {
    "command": "npx cdk synth --no-staging --no-notices -q -o {out}",
    "handlerEnv": "DD_LAMBDA_HANDLER",
    "dropEnv": "^(SENTRY_DSN|DD_.*)$",
    "environment": "sandbox"
  }
},
"doctor": { "manifestSources": ["infra"] }
```

| Key | Default | |
|---|---|---|
| `command` | none | Run with `sh -c` in `repoRoot`; `{out}` becomes a fresh directory under `dataDir` (quoted). It must write a cloud assembly (or `*.template.json` files) there, or one per app in subdirectories (`cdk synth --app a.ts -o {out}/a && cdk synth --app b.ts -o {out}/b`); a stack two apps share is read once. Leave it out to read templates something else writes to `dir` |
| `dir` | `{out}` | Where the templates are, relative to `repoRoot` |
| `handlerEnv` | none | A variable holding the handler (`<file>.<export>` relative to `repoRoot`), for functions whose `Handler` is a wrapper's, such as Datadog's. Without it (or for a function that lacks it) the handler is the function's `Handler` (or, for an image, `ImageConfig.Command`) inside its code asset's directory; an image's command whose module is not in that directory is taken relative to `repoRoot` |
| `dropEnv` | none | A regular expression for variables only a deployed function needs; they are left out |
| `environment` | none | The manifest's `environment` |
| `stacks` | every stack | A glob on stack names |

The built manifest is kept as `dataDir/manifest.json` (the synth output as
`dataDir/cdk.out`) with a record of what it was built from: the settings and
the files under `doctor.manifestSources` (by path, size and modification
time). `localaws serve` rebuilds it at start when that changed, and
`localaws manifest` rebuilds it on demand (`--refresh` even when nothing
changed); other commands use the last one built. `localaws doctor` reports a
manifest that is out of date. If a build fails, the error ends with the
command's output, and `serve` carries on with the last manifest built, if
there is one. While serving, a change to the infrastructure code prints a
hint to restart: a synth takes a while, and the server does not swap its
functions, queues and rules mid-run.

The synth sees localaws's AWS, never the real one: its environment has no
`AWS_*` settings of yours (credentials, profile, config files, endpoints),
but dummy credentials, `region`, and every `AWS_ENDPOINT_URL` pointing at a
local endpoint for the length of the build. That endpoint answers Secrets
Manager's `GetSecretValue` from `secrets` (so an app that reads a secret
while it synthesizes gets localaws's value, `{}` say) and STS's
`GetCallerIdentity` with `accountId` (the CDK CLI asks), and refuses
anything else at once; the refused calls are listed after the build. So
commit `cdk.context.json`, as lookups cannot reach AWS. The CDK CLI's
telemetry is turned off; pass `--no-notices` to skip its notices check.
Turn off asset staging (`--no-staging`), which would otherwise copy each
asset (for a Docker image, its whole build context) into the output on
every build. How the templates become a
manifest is in [MANIFEST.md](MANIFEST.md#from-a-cdk-synth).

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

## HubSpot and the database

In production, StackSync keeps a project's mirror tables (`hs_deals`,
`hs_associations_deal_flight_legs`, …) and HubSpot in step both ways. With
`hubspot.sync` in localaws.json, localaws does the same between its HubSpot
fake and the local database (the one `postgres` names; the sync is off when
the bridge is):

- **HubSpot → database.** Every change to the fake (the code's API calls,
  edits from the HubSpot tabs or `localaws hubspot`, `localaws hubspot put`)
  is written to the table that mirrors its type. An object's row is found by `id` and its columns for the
  properties the change set are updated; columns HubSpot has no value for are
  left alone. With no row, one is inserted and the table's defaults fill the
  rest (the StackSync uuid, generated columns). An archived object's rows are
  deleted. An association's rows are made to match the types HubSpot has
  between the two objects: one row per type, with the type id and label read
  from the table's first-named object (`hs_associations_company_flight_legs`
  holds the company's ids). Values are converted to the column: `""` is NULL
  except in text, dates from `YYYY-MM-DD` or midnight epoch milliseconds,
  timestamps from ISO 8601 or epoch milliseconds.
- **Database → HubSpot.** StackSync's triggers log each row change in its
  change-log table; localaws polls it and applies each change, oldest first:
  an insert or update sets the row's columns as properties (a NULL clears
  one HubSpot has), and a row with no `id` creates the object and gets its id
  written back. A delete archives the object or removes the association
  type. A `TRUNCATE` is reported and skipped. The change-log row is then
  deleted, unless a newer change replaced it meanwhile.
- **No echoes.** The change-log rows the sync's own writes make are deleted in
  the same transaction; a change the app made to the same row before is kept,
  so it still reaches HubSpot. The sync's writes to the fake are not written
  back.
- **Failures** are retried with a growing delay (up to 30 s) and listed,
  with each table's problems and the last writes in each direction, by the
  HubSpot tab (the TUI's `s`, the dashboard's "Sync with the database"
  section), `localaws hubspot sync` and `GET /_localaws/api/hubspot/sync`.
  The sync reconnects when the database restarts.
- **Deletes need ids.** A logged DELETE carries only the row's uuid, so
  localaws keeps each row's HubSpot id (in `<dataDir>/state/stacksync.json`,
  along with HubSpot changes not yet written) and reads them from the tables
  each time it connects.

### Which tables

Name the tables' prefix and localaws finds them when it connects, as
StackSync names them:

```jsonc
"hubspot": {
  "sync": {
    "tables": "hs_",
    "types": { "flight_legs": "p51409086_flight_legs", "aircraft": "p51409086_fleet", "guests": "p51409086_guests" },
    "properties": { "hs_flight_legs": { "operator_trip_id": "operator_trip_number" } }
  }
}
```

- **Objects.** A table with the prefix, an `id` column and a
  `stacksync_record_id_*` column mirrors the object type its name gives after
  the prefix: `types` maps the name (`flight_legs`) to the type, and HubSpot's
  standard objects need no entry (`deals`, `contacts`, `companies`, `emails`,
  `line_items`, `tickets`, `notes`, `calls`, `meetings`, `tasks`, `products`,
  `quotes`; singular or plural). `owners`, `pipelines` and `stages` mirror
  HubSpot APIs that are not CRM objects, so they are skipped (seed them with a
  scenario) unless `types` names them. A table whose type is unknown is
  skipped, saying which name to add to `types`.
- **Associations.** `<prefix>associations_<a>_<b>` tables get their two
  objects from their first two `<x>_id` columns in column order (not
  `association_type_id`), each resolved like a table name, so `company_id` is
  `companies` and `flight_legs_id` is whatever `types.flight_legs` says.
- **Direction.** A table is synced both ways when one of its enabled triggers
  writes StackSync's change log (StackSync's logging trigger), and HubSpot →
  database only otherwise (or when there is no change log).
- **Overrides.** `objects` and `associations` entries (below) still work, for
  tables with or without the prefix, and replace what was found for a table
  they name. `skip` leaves found tables out.

`localaws hubspot sync`, the TUI's sync view and the dashboard list every
table with the prefix, what was decided and why (`toDatabase: no
change-log trigger`, `HubSpot owners are not CRM objects…`); a `properties`
or `skip` entry that matches no table is shown as a problem.

| Key | Default | |
|---|---|---|
| `tables` | none | The prefix of the tables to find (`"hs_"`, or `"schema.hs_"`; `public` by default) |
| `types.<name>` | standard objects | A table's name after the prefix, or an association column's object (`flight_legs` for `flight_legs_id`), → its object type |
| `properties.<table>` | | Column → property renames for a found object table |
| `skip` | `[]` | Found tables not to sync |

Tables can also be listed one by one, with no prefix:

```jsonc
"hubspot": {
  "sync": {
    "changeLog": "stacksync_logging.change_history_7888b8ce", // default: the only stacksync_logging.change_history_*
    "pollIntervalMs": 500,
    "objects": {
      "hs_deals": { "type": "deals" },
      "hs_flight_legs": { "type": "p51409086_flight_legs", "properties": { "operator_trip_id": "operator_trip_number" } },
      "hs_emails": { "type": "emails", "direction": "toDatabase" }
    },
    "associations": {
      "hs_associations_deal_flight_legs": { "from": "deals", "to": "p51409086_flight_legs", "fromColumn": "deal_id", "toColumn": "flight_legs_id" }
    }
  }
}
```

| Key | Default | |
|---|---|---|
| `objects.<table>` | | A table (`"schema.table"`, or a table in `public`) → `{ "type", "properties", "skip", "direction" }`. Columns are properties of the same name; `properties` renames them (column → property); `skip` columns are not synced |
| `associations.<table>` | | `{ "from", "to", "fromColumn", "toColumn", "typeColumn", "labelColumn", "direction" }`; the type and label columns default to `association_type_id` and `association_label` |
| `direction` | `both` | `toDatabase` (HubSpot → database only) or `toHubSpot` |

Each table needs its `stacksync_record_id_*` uuid column, and an object table
an `id`. A table or column that does not exist is reported at startup and in
the status, and that table is not synced; the others are. The association
type ids in the rows depend on `hubspot.associationTypes` knowing each type's
id from the other side (`inverseDefaultTypeId`, `labels[].inverseTypeId`).

For a database restored from one StackSync kept in step with HubSpot,
import (`localaws hubspot sync import`, `I` in the TUI's sync view, or the
dashboard's button; `POST /_localaws/api/hubspot/sync/import`) loads its rows
into the fake; export writes every object and association of the synced
types in the fake to the tables (rows the fake has nothing for are left
alone).

## Scenarios

Some events reach a project without a webhook: a bank's service settles a
payment by writing to the database, an admin approves a quote in another
app, a client's ACH posts. Others need a row in place first: an inbox to
deliver mail to, the HubSpot pipelines a sync reads. A scenario is a named
sequence of steps that does one of these, with parameters asked for when it
runs. They live in `localaws.json`, or in files of their own (below):

```jsonc
"scenarios": {
  "ach-status": {
    "title": "Banking moves an ACH payment",
    "description": "What the bank's service does when a transfer posts, settles or returns.",
    "params": {
      "transferId": { "label": "Pending ACH payment", "required": true,
        "query": "SELECT transfer_id, 'payment ' || id || ' · $' || amount FROM payments WHERE status = 'pending' ORDER BY id DESC LIMIT 50" },
      "status": { "default": "settled", "choices": ["posted", "settled", "returned"] }
    },
    "steps": [
      { "id": "payment", "sql": "UPDATE payments SET status = :status WHERE transfer_id = :transferId RETURNING id, status" },
      { "wait": { "until": "SELECT status = 'COMPLETE' FROM payments WHERE id = {{steps.payment.rows.0.id}}", "timeoutSeconds": 30 } }
    ]
  }
}
```

**In files.** `"scenarios": "scenarios"` (a directory, relative to
localaws.json) reads every `*.json` file in it, one scenario per file, named
by the file: `scenarios/ach-status.json` holds the object that is
`"ach-status"`'s value above, and `//` comment lines are allowed as in
localaws.json. A glob works too (`"scenarios/banking-*.json"`,
`"scenarios/*/*.json"`). Files are checked like inline scenarios when
localaws.json is loaded, and an error names the file; two files of the same
name, a glob that matches nothing or a missing directory are errors. The
scenarios are listed in file-name order.

A parameter has a `label`, a `default`, `required`, fixed `choices`
(values, or `{ "value", "label" }`; a value outside them is refused) and a
`query` whose rows (`value[, label]`) are offered as further choices when
the run form opens. The query runs read-only and cannot use parameters.

Each step does one thing, and its result is shown when it ends:

| Step | Does | Output |
|---|---|---|
| `{ "sql": "…" }` or `{ "sql": ["…", "…"] }` | Runs the statements in one transaction on the Postgres the trigger bridge uses | `rows` (the last statement's that returned any, so a `RETURNING` clause), `rowsAffected`, each statement's, and `triggered`: the invocations triggers recorded |
| `{ "invoke": "<function>", "payload": {…}, "async": false }` | Invokes a function, synchronously unless `async` | `requestId`, `response`, `failed`, `errorType` |
| `{ "sqs": "<queue>", "body": "…" or {…}, "groupId", "dedupId" }` | Sends a message; a FIFO queue's ids default as the dashboard's do | `messageId` |
| `{ "webhook": { "provider", "event", "ref", "body", … } }` | Signs and sends a provider webhook: the object is the request `POST /_localaws/api/webhooks/send` takes | the function's `status` and `response` |
| `{ "webhook": { "provider", "action", "fields": {…} } }` | Runs one of the [External events](#external-events) (`localaws webhook ls` lists them): `{ "provider": "plaid", "action": "transfer", "fields": { "transferId": "{{params.transferId}}", "eventType": "returned" } }`. A field that is not given takes the form's default; a number is sent as its text | `summary`, each webhook's `results`, and the `object` the fake made or changed |
| `{ "http": "POST", "url": "…", "headers": {…}, "body": … }` | Sends a request to this machine only (`localhost`, `*.localhost`, loopback, or the host in `url`, such as `localaws` in Compose; a path is localaws's own), e.g. the app's API | `status`, `headers`, `body` |
| `{ "wait": 5 }` or `{ "wait": { "until": "<query>", "timeoutSeconds": 30, "intervalSeconds": 0.5 } }` | Pauses, or polls until the query returns a row whose first column is neither false nor NULL (30 s by default) | `row`: that row |

A step may have an `id` and a `title`. A step that fails (a SQL error, a
function that throws, a webhook or HTTP answer of 400 or more, a wait that
times out) stops the run, and the steps after it are not run.

**Templates** put a parameter or an earlier step's output into a step:
`{{params.transferId}}`, `{{steps.0.rows.0.id}}` or `{{steps.payment.rows.0.id}}`.
In SQL, `:name` is a parameter too. Values are never pasted into code:
- **SQL:** each value is a bound parameter (`$1`…), sent as text that
  Postgres reads as the type the statement needs; a JSON value is its JSON
  text. `:name` and `{{…}}` inside string literals, quoted identifiers,
  comments and dollar quotes are left alone, `::` casts are casts, and `$1`
  placeholders are refused.
- **JSON** (a payload, a body, a webhook request): a string that is only a
  template becomes the value itself (a number stays a number, an object an
  object); a template inside other text is text. `| number`, `| json` and
  `| string` convert, e.g. `"{{params.amount | number}}"`. The document is
  decoded and re-encoded, so a value cannot add a field.
- **URLs:** each value is escaped as one component. Other strings (a function
  or queue name, a header) take the text.

**Safety.** SQL runs only on the bridge's database, after the same check the
bridge makes (every host local); with the bridge off, SQL and `wait.until`
steps fail. Each statement has 60 seconds. A **dry run** runs only the SQL
steps, each in a transaction that is rolled back, and skips the rest. It
shows the rows a `RETURNING` clause would return, the counts, and the
invocations triggers would make (deferred triggers are fired before the
rollback, and with `postgres.immediate` the dry run's own transaction
records them locally, so nothing is invoked). Sequences still advance.

**Running.** From the TUI's Scenarios tab (`x` run, `D` dry run, `c`
cancel, `v` open an invocation, enter for the scenario and its last run), the
dashboard's Scenarios tab, or the CLI:

```bash
localaws scenario ls
localaws scenario show ach-status                  # parameters, with the query's choices
localaws scenario run ach-status transferId=ach_123 status=returned [--dry-run] [--json]
localaws scenario runs [name]
```

A run goes on in the background; each view follows its steps live. The run
lists the invocations recorded from its start until 30 seconds after it
ends, each tied to the step that made it (an `invoke`, or a trigger its SQL
fired). The last 50 runs are kept until localaws restarts. `scenario run`
exits non-zero when the run fails; ctrl-c cancels it.

The API: `GET /_localaws/api/scenarios`, `GET /_localaws/api/scenarios/<name>`
(with the queries' choices), `POST /_localaws/api/scenarios/<name>/run`
`{ "params": {…}, "dryRun": false }` (202 with the run),
`GET /_localaws/api/scenarios/runs[?scenario=&limit=]`,
`GET /_localaws/api/scenarios/runs/<id>`, and
`POST /_localaws/api/scenarios/runs/<id>/cancel`.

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
- **S3.** Path-style, or virtual-hosted on localaws's own host only. A write to a bucket nobody declared creates it,
  where S3 would answer `NoSuchBucket`. There are no versions or ACLs, and
  tags are only counted (`x-amz-tagging-count`); requests for those
  sub-resources answer `NotImplemented`. Signatures are not checked, but a
  presigned URL's expiry is.

## Safety

- It listens on `127.0.0.1` only (unless `listen` says otherwise), and
  answers only requests addressed to a local name (a loopback address,
  `localhost`, `*.localhost`, `host.docker.internal` or the host in `url`, with a bucket before it on its port) whose `Origin`, if any, is local too, so a web page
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

## In Docker Compose

To run localaws as a Compose service the other containers call, set these in
its environment, so one `localaws.json` serves both the host and Compose:

```yaml
environment:
  LOCALAWS_LISTEN: 0.0.0.0                 # reachable from the other containers
  LOCALAWS_URL: http://localaws:4566       # what it hands out: endpoints, queue URLs
  LOCALAWS_POSTGRES_URL: postgres://user:pass@postgres:5432/db
  LOCALAWS_LOCAL_HOSTS: api                # webhooks may post to http://api:...
ports: ['4566:4566']                       # the dashboard and host CLI at 127.0.0.1:4566
```

Add the database's service name to `postgres.allowedHosts`. A container
running `localaws run -- <command>` needs only `LOCALAWS_URL`. Because the
env files win over the environment, mount an empty file over any env file
that holds host-only values (`localhost`) and pass its variables through
Compose instead.

## Developing

```bash
./dev.sh test [-run X -v]  # go vet + tests (the Lambda tests start real Node processes)
./dev.sh build         # bin/localaws
./dev.sh serve --config ../my-project/tools/localaws/localaws.json
```

Go 1.25 and Node are needed; without Go, `dev.sh` builds in Docker and runs
the tests here. To try a change in a project, point its wrapper at your
build (e.g. `LOCALAWS_BIN=$PWD/bin/localaws`).

The test that sends pushes with the real firebase-admin, from a function
that reaches localaws only through the intercept preload, runs when
`LOCALAWS_TEST_FIREBASE_ADMIN` names a `node_modules` directory holding it
(`npm install firebase-admin@12`), and is skipped otherwise.

Releasing: push a `v*` tag. The release workflow builds the four binaries,
writes `checksums.txt`, and publishes them as a GitHub release.

| Path | |
|---|---|
| `main.go`, `cmd_*.go`, `doctor.go` | CLI |
| `internal/tui` | Terminal UI |
| `internal/server` | Wiring, request routing, function environments, dashboard |
| `internal/config` | `localaws.json` and the manifest |
| `internal/cdk` | The manifest from a CDK synth: running it, reading the templates, caching the result |
| `internal/lambda` | Function environments, Runtime API, Invoke, function URLs (`bootstrap.cjs` is the Node side) |
| `internal/sqs`, `internal/esm` | Queues; SQS → Lambda polling |
| `internal/events`, `internal/schedule` | Rules, event patterns, cron/rate |
| `internal/s3`, `internal/kms`, `internal/secrets` | Object store, encryption, secrets |
| `internal/pgbridge` | Trigger shim (`shim.sql`) and the listener |
| `internal/sendgrid`, `internal/slack`, `internal/twilio`, `internal/push`, `internal/hooks` | Catchers, all writing to `internal/outbox` |
| `internal/stripe`, `internal/hubspot`, `internal/nylas` | Stateful fakes (`hubspot/console.go` is the hand edits, `observe.go` what the sync watches) |
| `internal/stacksync` | HubSpot ↔ the database's mirror tables |
| `internal/scenarios` | Scenario steps, templates and runs |
| `internal/webhooks` | Signed webhooks into the local webhook functions; the Events catalog (`events.go`) |
| `internal/persona`, `internal/plaid` | The Persona and Plaid APIs a webhook receiver calls back |
| `internal/increase` | Increase's API (`increase.go` routing and lists, `objects.go`, `transfers.go` the money, `console.go` seeds and tools); `spec.json` is cut from Increase's OpenAPI spec by `extract_spec.py` |
| `internal/fragment` | Fragment's Billing API (`store.go` the rules, `render.go` the shapes, `search.go`), its Ledger (`ledger.go`) and the console actions (`console.go`) |
| `internal/dineup` | DineUp's catering API, its flights' orders and the deliveries about them |
| `internal/frankfurter` | Frankfurter's exchange rates from a fixed table |
| `internal/opensearch` | An in-memory OpenSearch (`opensearch.go` the REST routes and `_bulk`, `query.go` the query types and scoring) |
| `internal/traces` | OTLP/HTTP trace exports (`otlp.go` decodes protobuf and JSON, `traces.go` keeps them, `text.go` the terminal view) |
| `internal/intercept` | The outbound-HTTP preload (`intercept.cjs`) and its routing rules |
| `internal/googleauth` | The dummy Google service account and Google's OAuth token endpoint |
| `internal/replay` | Partner API recording |
| `internal/state`, `internal/guard` | Persistence, production guard |
