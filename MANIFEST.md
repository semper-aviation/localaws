# The manifest (schema 1)

The manifest tells localaws what to run: the functions and the queues,
event source mappings, EventBridge rules and buckets around them. A CDK
project can let localaws build it from the synth ([below](#from-a-cdk-synth)).
Otherwise the project generates it from its infrastructure code; commit it,
and add a test that fails when it no longer matches the stacks.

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

## From a CDK synth

With `"manifest": { "synth": {...} }` in `localaws.json` (see the README),
localaws runs the synth and reads its cloud assembly: the stacks its
`manifest.json` lists (including a stage's nested assembly), or, in a
directory without one, every `*.template.json` there and the assembly in
each subdirectory (one per app). A stack several apps share is read once. A stack's account and region
come from its environment, or `accountId` and `region` for an
environment-agnostic one.

- **Functions**: each `AWS::Lambda::Function` with a `FunctionName` (CDK's
  helper functions have generated names and are left out). `stack` is the
  stack's name. The handler comes from `handlerEnv`, else `Handler` (or an
  image's `ImageConfig.Command`) inside the code asset's directory, found
  from the asset metadata or the stack's `*.assets.json`. An image's command
  is relative to its task root, so when the asset's directory does not hold
  the command's module (a bundle its Dockerfile copies under the command's
  directory), the command is taken relative to `repoRoot`. `timeoutSeconds`,
  `memoryMB` and `reservedConcurrency` default as Lambda does (3, 128,
  none). `functionUrl` is set by an `AWS::Lambda::Url`.
- **Environment**: every variable must resolve (an `Fn::ImportValue`, say,
  is an error naming it), except those `dropEnv` matches. A real queue URL
  (`https://sqs.<region>.amazonaws.com/<account>/<name>`) and a queue's
  `Ref`/`QueueUrl` become `localaws:sqs-url:<name>`.
- **Queues**: each `AWS::SQS::Queue` with a `QueueName`, with its FIFO,
  visibility timeout, content-based deduplication and redrive policy.
- **Event source mappings**: those reading an SQS queue. Others (DynamoDB,
  Kinesis) are reported and left out.
- **Rules**: each `AWS::Events::Rule` with a Lambda or SQS target (others,
  such as SNS, stay in AWS), with its schedule, event pattern and each
  target's `Input`. The name is `Name`, else the construct id.
- **Buckets**: each `AWS::S3::Bucket` with a `BucketName`; `eventBridge`
  when its `NotificationConfiguration` (or CDK's
  `Custom::S3BucketNotifications`) turns on EventBridge.
- **External queues and buckets**: those an `AWS::IAM::Policy` grants
  access to by ARN that no stack creates. Wildcard ARNs name none.

Values are resolved through `Ref`, `Fn::GetAtt`, `Fn::Join` and
`Fn::Sub` over queues, functions, buckets and the pseudo parameters.
Names are sorted as `Intl.Collator('en')` sorts them, so a TypeScript
generator that did the same writes an identical file.
