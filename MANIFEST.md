# The manifest (schema 1)

The manifest tells localaws what to run: the functions and the queues,
event source mappings, EventBridge rules and buckets around them. A project
generates it from its infrastructure code; for CDK, synthesize the app and
read each stack's CloudFormation template. Commit it, and add a test that
fails when it no longer matches the stacks.

localaws refuses a manifest whose `schemaVersion` it does not read. A
change that would break existing manifests gets a new schema version.

```json
{
  "schemaVersion": 1,
  "environment": "sandbox",
  "functions": [],
  "queues": [],
  "eventSourceMappings": [],
  "rules": [],
  "buckets": []
}
```

Other top-level keys (a `generatedBy` note, say) are ignored.
[examples/manifest.json](examples/manifest.json) is a complete small one.

## `environment`

The deployed environment the names come from. The CLI lets you leave a
`-<environment>` suffix off function names.

Use the names of a real environment (usually sandbox) rather than inventing
local ones. Database triggers and stored configuration name real functions
and queues, and they should resolve locally without changes.

## `functions`

| Field | |
|---|---|
| `name` | Deployed function name |
| `stack` | Stack it belongs to (shown in listings) |
| `handler` | `<module path>.<export>`, relative to `repoRoot`, pointing at built JavaScript: `dist/payments/index.handler` loads `dist/payments/index.js` and calls `handler`. The file may be CommonJS or an ES module (`"type": "module"`) |
| `timeoutSeconds` | Enforced as in Lambda |
| `memoryMB` | Shown in listings; not enforced |
| `reservedConcurrency` | `null` for none. `0` disables the function, as in Lambda; anything lower than `functionConcurrency` caps it |
| `functionUrl` | `true` gives the function a local function URL |
| `environment` | The function's own variables (string values) |

Resolve CloudFormation references in `environment` when generating:
- a queue's URL → `localaws:sqs-url:<queue name>`
- a function's URL → `localaws:function-url:<function name>`
- anything else that only exists in AWS → the deployed value, or leave it out

## `queues`

| Field | |
|---|---|
| `name` | Queue name; FIFO names end in `.fifo` |
| `fifo` | |
| `visibilityTimeoutSeconds` | |
| `contentBasedDeduplication` | FIFO only |
| `deadLetterQueue`, `maxReceiveCount` | The redrive policy, or `null` |
| `external` | The stack imports the queue rather than creating it. Informational: localaws creates every queue |

## `eventSourceMappings`

SQS → Lambda. localaws polls the queue as Lambda would.

| Field | |
|---|---|
| `queue`, `function` | Names |
| `batchSize` | |
| `maxConcurrency` | `null` for none |
| `maxBatchingWindowSeconds` | |
| `reportBatchItemFailures` | Whether a `batchItemFailures` response is honoured. Without it the whole batch succeeds or fails, as in AWS |

## `rules`

EventBridge rules: a schedule, an event pattern, or both.

| Field | |
|---|---|
| `name`, `stack` | |
| `schedule` | `cron(min hour day-of-month month day-of-week year)` or `rate(N unit)`, in UTC; `null` for none |
| `eventPattern` | An EventBridge event pattern, or `null`. The events localaws emits are S3 "Object Created" events (`source: aws.s3`) from buckets with `eventBridge: true` |
| `targets` | `[{ "function": name or null, "queue": name or null, "input": constant JSON string or null }]`. A FIFO queue target gets the rule name as its message group |

## `buckets`

| Field | |
|---|---|
| `name` | A valid S3 bucket name (3-63 characters of lowercase letters, digits, `.` and `-`); localaws refuses to start otherwise |
| `eventBridge` | Send "Object Created" events to the rules |
| `external` | The stack imports the bucket. Informational: localaws creates every bucket |
