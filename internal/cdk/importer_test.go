package cdk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// testdata/goodwin is the first project's CDK synth: its two apps (the
// deployed one and the maintenance one) synthesized into {out}/main and
// {out}/maintenance, trimmed to the resource types read here. Its own
// TypeScript generator wrote localaws-manifest.json from the same stacks.
// The only difference is that the generator named each stack after its
// directory, where the apps name them as deployed.
var goodwinStackNames = map[string]string{
	"aaRewardsPosting":                  "aa-rewards-posting-stack-sandbox",
	"accountProvisioning":               "account-provisioning-stack-sandbox",
	"bulkAircraftUpdate":                "bulk-aircraft-update-stack-sandbox",
	"ckoWebhookCallback":                "cko-webhook-callback-stack-sandbox",
	"flightAvailabilityCleanup":         "flight-availability-cleanup-stack-sandbox",
	"flightAvailabilityNotifications":   "flight-availability-notifications-stack-sandbox",
	"hubspotBookTrip":                   "hubspot-book-trip-stack-sandbox",
	"increaseTransactionsReport":        "increase-transactions-report-stack-sandbox",
	"invoiceChangeSlackNotifications":   "invoice-change-slack-notifications-stack-sandbox",
	"invoiceSnapshot":                   "invoice-snapshot-stack-sandbox",
	"nylasWebhookCallback":              "nylas-webhook-callback-stack-sandbox",
	"nylasWebhookProcessor":             "nylas-webhook-processor-stack-sandbox",
	"operatorScheduler":                 "operator-scheduler-stack-sandbox",
	"operatorToolsEmailClassifier":      "operator-tools-email-classifier-stack-sandbox",
	"passUpdate":                        "pass-update-stack-sandbox",
	"paymentUpdateNotifications":        "payment-update-notifications-stack-sandbox",
	"personaWebhookCallback":            "persona-webhook-callback-stack-sandbox",
	"qrrApprovalNotifications":          "quote-response-notification-stack-sandbox",
	"quoteRequestOperatorEmailArchiver": "quote-request-operator-email-archiver-stack-sandbox",
	"reportGeneration":                  "report-generation-stack-sandbox",
	"sendgridWebhookCallback":           "sendgrid-webhook-callback-stack-sandbox",
	"stripeWebhookCallback":             "stripe-webhook-callback-stack-sandbox",
	"twilioWebhookCallback":             "twilio-webhook-callback-stack-sandbox",
	"zapierIntegrationDelivery":         "zapier-integration-delivery-stack-sandbox",
	"zapierIntegrationMaintenance":      "zapier-integration-maintenance-stack-sandbox",
	"zapierIntegrationPublisher":        "zapier-integration-publisher-stack-sandbox",
}

func TestImportMatchesTheProjectsOwnGenerator(t *testing.T) {
	raw, err := os.ReadFile("testdata/goodwin/localaws-manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	golden := string(raw)
	for dir, name := range goodwinStackNames {
		if !strings.Contains(golden, `"stack": "`+dir+`"`) {
			t.Fatalf("the golden manifest has no stack %s", dir)
		}
		golden = strings.ReplaceAll(golden, `"stack": "`+dir+`"`, `"stack": "`+name+`"`)
	}
	var note struct {
		GeneratedBy string `json:"generatedBy"`
	}
	_ = json.Unmarshal(raw, &note)
	m, err := Import("testdata/goodwin/cdk.out", Options{
		HandlerEnv:  "DD_LAMBDA_HANDLER",
		DropEnv:     regexp.MustCompile(`^(REGION|SENTRY_DSN|DD_.*)$`),
		Environment: "sandbox",
		GeneratedBy: note.GeneratedBy,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := m.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != golden {
		gotLines, wantLines := strings.Split(string(got), "\n"), strings.Split(golden, "\n")
		for i := range min(len(gotLines), len(wantLines)) {
			if gotLines[i] != wantLines[i] {
				t.Fatalf("differs at line %d:\n got: %s\nwant: %s", i+1, gotLines[i], wantLines[i])
			}
		}
		t.Fatalf("differs in length: %d lines, want %d", len(gotLines), len(wantLines))
	}
}

// template writes one stack's template (and optionally its assembly
// manifest) into a fresh directory.
func template(t *testing.T, resources string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "app.template.json"), []byte(`{"Resources": {`+resources+`}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const handlerEnv = `"Environment": {"Variables": {"HANDLER": "dist/a.handler"`

func TestResolvesIntrinsics(t *testing.T) {
	resources := `
		"Q": {"Type": "AWS::SQS::Queue", "Properties": {"QueueName": "orders"}},
		"B": {"Type": "AWS::S3::Bucket", "Properties": {"BucketName": "uploads"}},
		"Other": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "other", ` + handlerEnv + `}}}},
		"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "fn", ` + handlerEnv + `,
			"REF_QUEUE": {"Ref": "Q"},
			"ATT_QUEUE_URL": {"Fn::GetAtt": ["Q", "QueueUrl"]},
			"ATT_QUEUE_NAME": {"Fn::GetAtt": "Q.QueueName"},
			"ATT_QUEUE_ARN": {"Fn::GetAtt": ["Q", "Arn"]},
			"REF_FUNCTION": {"Ref": "Other"},
			"ATT_FUNCTION_ARN": {"Fn::GetAtt": ["Other", "Arn"]},
			"REF_BUCKET": {"Ref": "B"},
			"ATT_BUCKET_ARN": {"Fn::GetAtt": ["B", "Arn"]},
			"PSEUDO": {"Fn::Join": ["/", [{"Ref": "AWS::Partition"}, {"Ref": "AWS::Region"}, {"Ref": "AWS::AccountId"}, {"Ref": "AWS::URLSuffix"}, {"Ref": "AWS::StackName"}]]},
			"REAL_QUEUE_URL": {"Fn::Join": ["", ["https://sqs.", {"Ref": "AWS::Region"}, ".amazonaws.com/", {"Ref": "AWS::AccountId"}, "/orders"]]},
			"SUB": {"Fn::Sub": "${B}/${Q.QueueName}/${!Literal}/${AWS::Region}"},
			"SUB_VARS": {"Fn::Sub": ["${Host}:${Port}", {"Host": {"Ref": "B"}, "Port": 5432}]},
			"NUMBER": 300
		}}}}`
	m, err := Import(template(t, resources), Options{HandlerEnv: "HANDLER", AccountID: "123456789012", Region: "eu-west-1"})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range m.Functions[0].Environment {
		got[v.key] = v.value
	}
	want := map[string]string{
		"HANDLER":          "dist/a.handler",
		"REF_QUEUE":        "localaws:sqs-url:orders",
		"ATT_QUEUE_URL":    "localaws:sqs-url:orders",
		"ATT_QUEUE_NAME":   "orders",
		"ATT_QUEUE_ARN":    "arn:aws:sqs:eu-west-1:123456789012:orders",
		"REF_FUNCTION":     "other",
		"ATT_FUNCTION_ARN": "arn:aws:lambda:eu-west-1:123456789012:function:other",
		"REF_BUCKET":       "uploads",
		"ATT_BUCKET_ARN":   "arn:aws:s3:::uploads",
		"PSEUDO":           "aws/eu-west-1/123456789012/amazonaws.com/app",
		"REAL_QUEUE_URL":   "localaws:sqs-url:orders",
		"SUB":              "uploads/orders/${Literal}/eu-west-1",
		"SUB_VARS":         "uploads:5432",
		"NUMBER":           "300",
	}
	if m.Functions[0].Name != "fn" {
		t.Fatalf("functions %+v", m.Functions)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestRefusesWhatCannotRunLocally(t *testing.T) {
	cases := []struct {
		name, resources, want string
	}{
		{"a variable that only exists in AWS",
			`"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "fn", ` + handlerEnv + `, "VPC": {"Fn::ImportValue": "vpc-id"}}}}}`,
			`app: cannot resolve fn's environment variable VPC: {"Fn::ImportValue":"vpc-id"}`},
		{"a function with no handler",
			`"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "fn", "PackageType": "Image"}}`,
			"app: fn (F) has no HANDLER and no Handler to run locally"},
		{"an image whose command is a wrapper's",
			`"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "fn", "PackageType": "Image", "ImageConfig": {"Command": ["/opt/nodejs/node_modules/datadog-lambda-js/handler.handler"]}}}`,
			`app: fn (F) has the handler "/opt/nodejs/node_modules/datadog-lambda-js/handler.handler", a path inside its image`},
		{"a zip function whose code is not an asset",
			`"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "fn", "Handler": "index.handler", "Code": {"S3Bucket": "b", "S3Key": "k.zip"}}}`,
			`app: fn (F) has code that is not an asset of this synth, so its handler "index.handler" cannot be found`},
		{"an SQS mapping whose queue does not resolve",
			`"Q": {"Type": "AWS::SQS::Queue", "Properties": {}},
			 "M": {"Type": "AWS::Lambda::EventSourceMapping", "Properties": {"EventSourceArn": {"Fn::GetAtt": ["Q", "Arn"]}, "FunctionName": "fn"}}`,
			"app: cannot resolve event source mapping M's source"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Import(template(t, tc.resources), Options{HandlerEnv: "HANDLER", AccountID: "1", Region: "r"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v, want %q", err, tc.want)
			}
		})
	}
}

func TestReadsHandlersFromCodeAssets(t *testing.T) {
	repo := t.TempDir()
	out := filepath.Join(repo, ".localaws", "cdk.out")
	_ = os.MkdirAll(out, 0o755)
	_ = os.WriteFile(filepath.Join(out, "app.template.json"), []byte(`{"Resources": {
		"Zip": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "zip", "Handler": "index.handler", "Code": {"S3Bucket": "b", "S3Key": "abc.zip"}}},
		"Meta": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "meta", "Handler": "main.run", "Code": {"S3Bucket": "b", "S3Key": "def.zip"}},
			"Metadata": {"aws:asset:path": "`+filepath.Join(repo, "services", "meta")+`"}},
		"Staged": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "staged", "Handler": "index.handler", "Code": {"S3Bucket": "b", "S3Key": "fff.zip"}},
			"Metadata": {"aws:asset:path": "asset.fff"}},
		"Image": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "image", "PackageType": "Image",
			"Code": {"ImageUri": {"Fn::Sub": "1.dkr.ecr.r.${AWS::URLSuffix}/repo:999"}}, "ImageConfig": {"Command": ["dist/img.handler"]}}},
		"Context": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "context", "PackageType": "Image",
			"Code": {"ImageUri": {"Fn::Sub": "1.dkr.ecr.r.${AWS::URLSuffix}/repo:888"}}, "ImageConfig": {"Command": ["index.handler"]}}},
		"Bundle": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "bundle", "PackageType": "Image",
			"Code": {"ImageUri": {"Fn::Sub": "1.dkr.ecr.r.${AWS::URLSuffix}/repo:777"}}, "ImageConfig": {"Command": ["dist/stacks/fn/handler/index.handler"]}}}
	}}`), 0o644)
	// An image built from its own directory, copied to the task root.
	context := filepath.Join(repo, "services", "img")
	_ = os.MkdirAll(context, 0o755)
	_ = os.WriteFile(filepath.Join(context, "index.js"), nil, 0o644)
	// A bundle copied under the command's directory in its image
	// (COPY . ${LAMBDA_TASK_ROOT}/dist/stacks/fn/handler/), which the
	// repository's own build lays out the same way.
	bundle := filepath.Join(repo, "cdk.out", "bundles", "fn")
	_ = os.MkdirAll(bundle, 0o755)
	_ = os.WriteFile(filepath.Join(bundle, "index.js"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(out, "app.assets.json"), []byte(`{
		"files": {"abc": {"source": {"path": "`+filepath.Join(repo, "services", "zip")+`", "packaging": "zip"}}},
		"dockerImages": {"999": {"source": {"directory": "`+repo+`"}},
			"888": {"source": {"directory": "`+context+`"}},
			"777": {"source": {"directory": "`+bundle+`"}}}}`), 0o644)
	read := t.TempDir()
	_ = os.CopyFS(read, os.DirFS(out))

	// Read from one place, as the build does, but resolved where the
	// assembly ends up.
	m, err := Import(read, Options{RepoRoot: repo, AssemblyDir: out})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, fn := range m.Functions {
		got[fn.Name] = fn.Handler
	}
	want := map[string]string{
		"zip":     "services/zip/index.handler",
		"meta":    "services/meta/main.run",
		"staged":  ".localaws/cdk.out/asset.fff/index.handler",
		"image":   "dist/img.handler",
		"context": "services/img/index.handler",
		"bundle":  "dist/stacks/fn/handler/index.handler",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s handler = %q, want %q", k, got[k], v)
		}
	}
}

func TestReadsTheAssemblyManifest(t *testing.T) {
	dir := t.TempDir()
	fn := func(name string) string {
		return `{"Resources": {"F": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "` + name + `", "Handler": "x.h",
			"Environment": {"Variables": {"H": "x.h", "ARN": {"Fn::GetAtt": ["Q", "Arn"]}}}}},
			"Q": {"Type": "AWS::SQS::Queue", "Properties": {"QueueName": "q-` + name + `"}}}}`
	}
	_ = os.WriteFile(filepath.Join(dir, "live.template.json"), []byte(fn("live")), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "stale.template.json"), []byte(fn("stale")), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "assembly-Prod"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "assembly-Prod", "ProdApp.template.json"), []byte(fn("staged")), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"version": "54.0.0", "artifacts": {
		"live": {"type": "aws:cloudformation:stack", "environment": "aws://111111111111/eu-west-3", "properties": {"templateFile": "live.template.json", "stackName": "live-stack"}},
		"assembly-Prod": {"type": "cdk:cloud-assembly", "properties": {"directoryName": "assembly-Prod"}},
		"tree": {"type": "cdk:tree", "properties": {"file": "tree.json"}}}}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "assembly-Prod", "manifest.json"), []byte(`{"artifacts": {
		"ProdApp": {"type": "aws:cloudformation:stack", "environment": "aws://unknown-account/unknown-region", "properties": {"templateFile": "ProdApp.template.json"}}}}`), 0o644)

	m, err := Import(dir, Options{HandlerEnv: "H", AccountID: "000000000000", Region: "us-east-2"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range m.Functions {
		var arn string
		for _, v := range f.Environment {
			if v.key == "ARN" {
				arn = v.value
			}
		}
		got = append(got, f.Stack+" "+f.Name+" "+arn)
	}
	want := []string{
		"live-stack live arn:aws:sqs:eu-west-3:111111111111:q-live",
		"ProdApp staged arn:aws:sqs:us-east-2:000000000000:q-staged",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("functions %q, want %q (the stale template left out, the stage's read, each stack's own account)", got, want)
	}

	m, err = Import(dir, Options{HandlerEnv: "H", Stacks: "live-*"})
	if err != nil || len(m.Functions) != 1 || m.Functions[0].Name != "live" {
		t.Fatalf("stacks glob: %v %+v", err, m)
	}
}

func TestReadsEachAppsAssembly(t *testing.T) {
	dir := t.TempDir()
	shared := `{"Resources": {"R": {"Type": "AWS::Events::Rule", "Properties": {"Name": "nightly", "ScheduleExpression": "rate(1 day)",
		"Targets": [{"Arn": "arn:aws:lambda:r:1:function:fn", "Id": "t"}]}}}}`
	for app, own := range map[string]string{"main": "api", "maintenance": "bulk"} {
		_ = os.MkdirAll(filepath.Join(dir, app), 0o755)
		_ = os.WriteFile(filepath.Join(dir, app, "networking.template.json"), []byte(shared), 0o644)
		_ = os.WriteFile(filepath.Join(dir, app, own+".template.json"), []byte(`{"Resources": {"Q": {"Type": "AWS::SQS::Queue", "Properties": {"QueueName": "`+own+`-q"}}}}`), 0o644)
		_ = os.WriteFile(filepath.Join(dir, app, "manifest.json"), []byte(`{"artifacts": {
			"networking": {"type": "aws:cloudformation:stack", "properties": {"templateFile": "networking.template.json"}},
			"`+own+`": {"type": "aws:cloudformation:stack", "properties": {"templateFile": "`+own+`.template.json"}}}}`), 0o644)
	}
	m, err := Import(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Queues) != 2 || m.Queues[0].Name != "api-q" || m.Queues[1].Name != "bulk-q" {
		t.Fatalf("queues %+v, want each app's", m.Queues)
	}
	if len(m.Rules) != 1 {
		t.Fatalf("rules %+v, want the stack both apps have read once", m.Rules)
	}
}

func TestBuildsTheRestOfTheManifest(t *testing.T) {
	resources := `
		"Dlq": {"Type": "AWS::SQS::Queue", "Properties": {"QueueName": "jobs-dlq.fifo", "FifoQueue": true}},
		"Jobs": {"Type": "AWS::SQS::Queue", "Properties": {"QueueName": "jobs.fifo", "FifoQueue": true, "ContentBasedDeduplication": true, "VisibilityTimeout": 90,
			"RedrivePolicy": {"deadLetterTargetArn": {"Fn::GetAtt": ["Dlq", "Arn"]}, "maxReceiveCount": 3}}},
		"Worker": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "worker", "Timeout": 60, "MemorySize": 256, "ReservedConcurrentExecutions": 2, ` + handlerEnv + `}}}},
		"Hook": {"Type": "AWS::Lambda::Function", "Properties": {"FunctionName": "hook", ` + handlerEnv + `}}}},
		"Helper": {"Type": "AWS::Lambda::Function", "Properties": {"Handler": "index.handler"}},
		"HookUrl": {"Type": "AWS::Lambda::Url", "Properties": {"TargetFunctionArn": {"Fn::GetAtt": ["Hook", "Arn"]}}},
		"Map": {"Type": "AWS::Lambda::EventSourceMapping", "Properties": {"EventSourceArn": {"Fn::GetAtt": ["Jobs", "Arn"]}, "FunctionName": {"Ref": "Worker"},
			"BatchSize": 1, "MaximumBatchingWindowInSeconds": 5, "ScalingConfig": {"MaximumConcurrency": 4}, "FunctionResponseTypes": ["ReportBatchItemFailures"]}},
		"Stream": {"Type": "AWS::Lambda::EventSourceMapping", "Properties": {"EventSourceArn": {"Fn::GetAtt": ["Table", "StreamArn"]}, "FunctionName": {"Ref": "Worker"}}},
		"Table": {"Type": "AWS::DynamoDB::Table", "Properties": {}},
		"Nightly": {"Type": "AWS::Events::Rule", "Properties": {"ScheduleExpression": "cron(0 6 * * ? *)",
			"Targets": [{"Arn": {"Fn::GetAtt": ["Worker", "Arn"]}, "Id": "t1", "Input": "{\"job\":\"nightly\"}"},
			            {"Arn": "arn:aws:sns:us-east-2:1:alerts", "Id": "t2"}]},
			"Metadata": {"aws:cdk:path": "app/Nightly/Resource"}},
		"Uploads": {"Type": "AWS::Events::Rule", "Properties": {"Name": "uploads-rule",
			"EventPattern": {"source": ["aws.s3"], "detail": {"bucket": {"name": ["files"]}}, "detail-type": ["Object Created"]},
			"Targets": [{"Arn": {"Fn::GetAtt": ["Jobs", "Arn"]}, "Id": "q"}]}},
		"SnsOnly": {"Type": "AWS::Events::Rule", "Properties": {"ScheduleExpression": "rate(1 hour)", "Targets": [{"Arn": "arn:aws:sns:us-east-2:1:alerts", "Id": "t"}]}},
		"Files": {"Type": "AWS::S3::Bucket", "Properties": {"BucketName": "files"}},
		"Inline": {"Type": "AWS::S3::Bucket", "Properties": {"BucketName": "inline", "NotificationConfiguration": {"EventBridgeConfiguration": {"EventBridgeEnabled": true}}}},
		"FilesNotifications": {"Type": "Custom::S3BucketNotifications", "Properties": {"BucketName": {"Ref": "Files"}, "NotificationConfiguration": {"EventBridgeConfiguration": {}}}},
		"Policy": {"Type": "AWS::IAM::Policy", "Properties": {"PolicyDocument": {"Statement": [
			{"Effect": "Allow", "Resource": [{"Fn::GetAtt": ["Jobs", "Arn"]}, "arn:aws:sqs:us-east-2:1:shared-events", "arn:aws:sqs:us-east-2:1:prefix-*"]},
			{"Effect": "Allow", "Resource": {"Fn::Join": ["", ["arn:aws:s3:::reports", "/*"]]}}]}}}`
	m, err := Import(template(t, resources), Options{HandlerEnv: "HANDLER", AccountID: "1", Region: "us-east-2"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := m.Marshal()
	want := `{
  "schemaVersion": 1,
  "generatedBy": "",
  "environment": "",
  "functions": [
    {
      "name": "hook",
      "stack": "app",
      "handler": "dist/a.handler",
      "timeoutSeconds": 3,
      "memoryMB": 128,
      "reservedConcurrency": null,
      "functionUrl": true,
      "environment": {
        "HANDLER": "dist/a.handler"
      }
    },
    {
      "name": "worker",
      "stack": "app",
      "handler": "dist/a.handler",
      "timeoutSeconds": 60,
      "memoryMB": 256,
      "reservedConcurrency": 2,
      "functionUrl": false,
      "environment": {
        "HANDLER": "dist/a.handler"
      }
    }
  ],
  "queues": [
    {
      "name": "jobs-dlq.fifo",
      "fifo": true,
      "visibilityTimeoutSeconds": 30,
      "contentBasedDeduplication": false,
      "deadLetterQueue": null,
      "maxReceiveCount": null,
      "external": false
    },
    {
      "name": "jobs.fifo",
      "fifo": true,
      "visibilityTimeoutSeconds": 90,
      "contentBasedDeduplication": true,
      "deadLetterQueue": "jobs-dlq.fifo",
      "maxReceiveCount": 3,
      "external": false
    },
    {
      "name": "shared-events",
      "fifo": false,
      "visibilityTimeoutSeconds": 30,
      "contentBasedDeduplication": false,
      "deadLetterQueue": null,
      "maxReceiveCount": null,
      "external": true
    }
  ],
  "eventSourceMappings": [
    {
      "queue": "jobs.fifo",
      "function": "worker",
      "batchSize": 1,
      "maxConcurrency": 4,
      "maxBatchingWindowSeconds": 5,
      "reportBatchItemFailures": true
    }
  ],
  "rules": [
    {
      "name": "Nightly",
      "stack": "app",
      "schedule": "cron(0 6 * * ? *)",
      "eventPattern": null,
      "targets": [
        {
          "function": "worker",
          "queue": null,
          "input": "{\"job\":\"nightly\"}"
        }
      ]
    },
    {
      "name": "uploads-rule",
      "stack": "app",
      "schedule": null,
      "eventPattern": {
        "source": [
          "aws.s3"
        ],
        "detail": {
          "bucket": {
            "name": [
              "files"
            ]
          }
        },
        "detail-type": [
          "Object Created"
        ]
      },
      "targets": [
        {
          "function": null,
          "queue": "jobs.fifo",
          "input": null
        }
      ]
    }
  ],
  "buckets": [
    {
      "name": "files",
      "eventBridge": true,
      "external": false
    },
    {
      "name": "inline",
      "eventBridge": true,
      "external": false
    },
    {
      "name": "reports",
      "eventBridge": false,
      "external": true
    }
  ]
}
`
	if string(got) != want {
		t.Fatalf("manifest:\n%s\nwant:\n%s", got, want)
	}
	if len(m.Warnings) != 1 || !strings.Contains(m.Warnings[0], "event source mapping Stream reads something other than SQS") {
		t.Fatalf("warnings %q", m.Warnings)
	}
}

// The order Node's Intl.Collator('en') gives these names (and so the order a
// TypeScript generator writes them in), captured from Node 22.
func TestSortsNamesAsIntlCollator(t *testing.T) {
	want := []string{"a1", "a10", "a2", "ab", "aB", "Ab", "AB", "AB_C", "AB-C", "AB.C", "ABC", "alpha", "DD_API", "DD-API", "DDAPI", "eclair",
		"invoice-snapshot-Rule-sandbox", "NylasS3PutRule", "operator-scheduler-Rule-sandbox", "Q", "q_x", "q-dlq", "q-dlq.fifo", "q.fifo",
		"q.fifo-dlq", "x", "x y", "X_1", "x:1", "x/1", "x0", "Zeta"}
	byName := map[string]string{}
	for _, s := range want {
		byName[s] = s
	}
	coll := newCollator()
	got := sortedValues(byName, func(a, b string) bool { return coll.CompareString(a, b) < 0 })
	if !slices.Equal(got, want) {
		t.Fatalf("order\n %q\nwant\n %q", got, want)
	}
}
