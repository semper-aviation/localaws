// Package cdk builds the manifest (MANIFEST.md) from a CDK app's
// synthesized CloudFormation templates, so a project need not generate and
// commit one: it runs the project's synth command, reads the cloud assembly
// and caches the result in the data directory.
package cdk

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// Options say how templates become a manifest.
type Options struct {
	// HandlerEnv names a variable holding the handler, for functions whose
	// Handler is a wrapper's (Datadog's DD_LAMBDA_HANDLER, say).
	HandlerEnv string
	// DropEnv matches variables that only make sense deployed.
	DropEnv *regexp.Regexp
	// Environment is the manifest's environment.
	Environment string
	// Stacks, a glob on stack names, limits the stacks read.
	Stacks string
	// RepoRoot is what handler paths built from asset paths are relative to.
	RepoRoot string
	// AccountID and Region stand in for an environment-agnostic stack's.
	AccountID, Region string
	// AssemblyDir is where the assembly will live, when it is read before
	// being moved there: relative asset paths resolve against it.
	AssemblyDir string
	// GeneratedBy is the manifest's generatedBy note.
	GeneratedBy string
}

// Manifest is the manifest as written: the fields MANIFEST.md lists, with
// nulls where it has them.
type Manifest struct {
	SchemaVersion       int                  `json:"schemaVersion"`
	GeneratedBy         string               `json:"generatedBy"`
	Environment         string               `json:"environment"`
	Functions           []Function           `json:"functions"`
	Queues              []Queue              `json:"queues"`
	EventSourceMappings []EventSourceMapping `json:"eventSourceMappings"`
	Rules               []Rule               `json:"rules"`
	Buckets             []Bucket             `json:"buckets"`
	// Warnings are what the templates had that cannot run locally.
	Warnings []string `json:"-"`
}

type Function struct {
	Name                string     `json:"name"`
	Stack               string     `json:"stack"`
	Handler             string     `json:"handler"`
	TimeoutSeconds      int64      `json:"timeoutSeconds"`
	MemoryMB            int64      `json:"memoryMB"`
	ReservedConcurrency *int64     `json:"reservedConcurrency"`
	FunctionURL         bool       `json:"functionUrl"`
	Environment         orderedEnv `json:"environment"`
}

type Queue struct {
	Name                      string  `json:"name"`
	Fifo                      bool    `json:"fifo"`
	VisibilityTimeoutSeconds  int64   `json:"visibilityTimeoutSeconds"`
	ContentBasedDeduplication bool    `json:"contentBasedDeduplication"`
	DeadLetterQueue           *string `json:"deadLetterQueue"`
	MaxReceiveCount           *int64  `json:"maxReceiveCount"`
	External                  bool    `json:"external"`
}

type EventSourceMapping struct {
	Queue                    string `json:"queue"`
	Function                 string `json:"function"`
	BatchSize                int64  `json:"batchSize"`
	MaxConcurrency           *int64 `json:"maxConcurrency"`
	MaxBatchingWindowSeconds int64  `json:"maxBatchingWindowSeconds"`
	ReportBatchItemFailures  bool   `json:"reportBatchItemFailures"`
}

type Rule struct {
	Name         string          `json:"name"`
	Stack        string          `json:"stack"`
	Schedule     *string         `json:"schedule"`
	EventPattern json.RawMessage `json:"eventPattern"`
	Targets      []RuleTarget    `json:"targets"`
}

type RuleTarget struct {
	Function *string `json:"function"`
	Queue    *string `json:"queue"`
	Input    *string `json:"input"`
}

type Bucket struct {
	Name        string `json:"name"`
	EventBridge bool   `json:"eventBridge"`
	External    bool   `json:"external"`
}

// orderedEnv keeps a function's variables in the manifest's name order.
type orderedEnv []envVar

type envVar struct{ key, value string }

func (e orderedEnv) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, v := range e {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(jsonString(v.key))
		b.WriteByte(':')
		b.Write(jsonString(v.value))
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func jsonString(s string) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// Marshal writes the manifest as JSON.stringify(manifest, null, 2) would,
// so a project's own generator and this one produce the same file.
func (m *Manifest) Marshal() ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// newCollator orders names as Intl.Collator('en') does, the order a
// TypeScript generator sorts with: case and punctuation count for less than
// letters, so "NylasS3PutRule" sits between "invoice…" and "operator…". A
// collator is not safe for concurrent use; each import makes its own.
func newCollator() *collate.Collator {
	return collate.New(language.English)
}

type stack struct {
	name      string
	file      string
	dir       string // where the template's relative asset paths resolve
	account   string
	region    string
	resources []resource
	byID      map[string]*resource
	assets    assetManifest
}

type resource struct {
	id       string
	Type     string
	props    map[string]any
	rawProps map[string]json.RawMessage
	metadata map[string]any
}

// Import reads the cloud assembly (or directory of *.template.json files)
// in dir and builds the manifest.
func Import(dir string, opts Options) (*Manifest, error) {
	stacks, err := readAssembly(dir, opts)
	if err != nil {
		return nil, err
	}
	if len(stacks) == 0 {
		if opts.Stacks != "" {
			return nil, fmt.Errorf("%s has no stack templates matching %q", dir, opts.Stacks)
		}
		return nil, fmt.Errorf("%s has no stack templates (*.template.json)", dir)
	}
	return build(stacks, opts)
}

func build(stacks []*stack, opts Options) (*Manifest, error) {
	m := &Manifest{
		SchemaVersion:       1,
		GeneratedBy:         opts.GeneratedBy,
		Environment:         opts.Environment,
		Functions:           []Function{},
		Queues:              []Queue{},
		EventSourceMappings: []EventSourceMapping{},
		Rules:               []Rule{},
		Buckets:             []Bucket{},
	}
	functions := map[string]Function{}
	queues := map[string]Queue{}
	buckets := map[string]Bucket{}
	urlFunctions := map[string]bool{}
	externalQueues := map[string]bool{}
	externalBuckets := map[string]bool{}
	coll := newCollator()

	for _, st := range stacks {
		for _, r := range st.ofType("AWS::Lambda::Function") {
			name, ok := r.props["FunctionName"].(string)
			if !ok {
				// CDK's own helper functions (log retention, bucket
				// notifications) have generated names and are not ours to run.
				continue
			}
			fn, err := st.function(r, name, opts, coll)
			if err != nil {
				return nil, err
			}
			functions[name] = fn
		}

		for _, r := range st.ofType("AWS::SQS::Queue") {
			name, ok := r.props["QueueName"].(string)
			if !ok {
				continue
			}
			q := Queue{
				Name:                      name,
				Fifo:                      r.props["FifoQueue"] == true,
				VisibilityTimeoutSeconds:  numberOr(r.props["VisibilityTimeout"], 30),
				ContentBasedDeduplication: r.props["ContentBasedDeduplication"] == true,
			}
			if redrive, ok := r.props["RedrivePolicy"].(map[string]any); ok {
				if arn, ok := st.resolve(redrive["deadLetterTargetArn"]); ok {
					if dlq, ok := sqsNameFromARN(arn); ok {
						q.DeadLetterQueue = &dlq
					}
				}
				q.MaxReceiveCount = number(redrive["maxReceiveCount"])
			}
			queues[name] = q
		}

		for _, r := range st.ofType("AWS::Lambda::EventSourceMapping") {
			esm, ok, err := st.eventSourceMapping(r)
			if err != nil {
				return nil, err
			}
			if !ok {
				m.Warnings = append(m.Warnings, fmt.Sprintf("%s: event source mapping %s reads something other than SQS; it does not run locally", st.name, r.id))
				continue
			}
			m.EventSourceMappings = append(m.EventSourceMappings, esm)
		}

		for _, r := range st.ofType("AWS::Lambda::Url") {
			if arn, ok := st.resolve(r.props["TargetFunctionArn"]); ok {
				if name, ok := lambdaNameFromARN(arn); ok {
					arn = name
				}
				urlFunctions[arn] = true
			}
		}

		for _, r := range st.ofType("AWS::Events::Rule") {
			if rule, ok := st.rule(r); ok {
				m.Rules = append(m.Rules, rule)
			}
		}

		// CDK turns on a bucket's EventBridge notifications with a custom
		// resource that names the bucket by Ref.
		eventBridgeBuckets := map[string]bool{}
		for _, r := range st.ofType("Custom::S3BucketNotifications") {
			ref, _ := r.props["BucketName"].(map[string]any)
			id, _ := ref["Ref"].(string)
			if config, ok := r.props["NotificationConfiguration"].(map[string]any); ok && id != "" {
				if _, on := config["EventBridgeConfiguration"]; on {
					eventBridgeBuckets[id] = true
				}
			}
		}
		for _, r := range st.ofType("AWS::S3::Bucket") {
			name, ok := r.props["BucketName"].(string)
			if !ok {
				continue
			}
			inline := false
			if config, ok := r.props["NotificationConfiguration"].(map[string]any); ok {
				_, inline = config["EventBridgeConfiguration"]
			}
			buckets[name] = Bucket{Name: name, EventBridge: eventBridgeBuckets[r.id] || inline}
		}

		// Queues and buckets a stack only references by ARN in a grant,
		// created up front so the first send or write to them works.
		for _, r := range st.ofType("AWS::IAM::Policy") {
			document, _ := r.props["PolicyDocument"].(map[string]any)
			statements, _ := document["Statement"].([]any)
			for _, s := range statements {
				statement, ok := s.(map[string]any)
				if !ok {
					continue
				}
				list, ok := statement["Resource"].([]any)
				if !ok {
					list = []any{statement["Resource"]}
				}
				for _, raw := range list {
					arn, ok := st.resolve(raw)
					if !ok {
						continue
					}
					if q, ok := sqsNameFromARN(arn); ok {
						externalQueues[q] = true
					}
					if b, ok := s3BucketFromARN(arn); ok {
						externalBuckets[b] = true
					}
				}
			}
		}
	}

	for name := range urlFunctions {
		if fn, ok := functions[name]; ok {
			fn.FunctionURL = true
			functions[name] = fn
		}
	}
	for name := range externalQueues {
		if _, ok := queues[name]; !ok {
			queues[name] = Queue{Name: name, Fifo: strings.HasSuffix(name, ".fifo"), VisibilityTimeoutSeconds: 30, External: true}
		}
	}
	for name := range externalBuckets {
		if _, ok := buckets[name]; !ok {
			buckets[name] = Bucket{Name: name, External: true}
		}
	}

	less := func(a, b string) bool { return coll.CompareString(a, b) < 0 }
	m.Functions = sortedValues(functions, less)
	m.Queues = sortedValues(queues, less)
	m.Buckets = sortedValues(buckets, less)
	sort.SliceStable(m.EventSourceMappings, func(i, j int) bool {
		return less(m.EventSourceMappings[i].Queue, m.EventSourceMappings[j].Queue)
	})
	sort.SliceStable(m.Rules, func(i, j int) bool { return less(m.Rules[i].Name, m.Rules[j].Name) })
	return m, nil
}

func sortedValues[T any](byName map[string]T, less func(a, b string) bool) []T {
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	// Byte order first, so names the collator ties come out the same way
	// every run.
	sort.Strings(names)
	sort.SliceStable(names, func(i, j int) bool { return less(names[i], names[j]) })
	out := make([]T, 0, len(names))
	for _, name := range names {
		out = append(out, byName[name])
	}
	return out
}

func (st *stack) function(r *resource, name string, opts Options, coll *collate.Collator) (Function, error) {
	fn := Function{
		Name:                name,
		Stack:               st.name,
		TimeoutSeconds:      numberOr(r.props["Timeout"], 3),
		MemoryMB:            numberOr(r.props["MemorySize"], 128),
		ReservedConcurrency: number(r.props["ReservedConcurrentExecutions"]),
		Environment:         orderedEnv{},
	}
	environment, _ := r.props["Environment"].(map[string]any)
	variables, _ := environment["Variables"].(map[string]any)
	for key, raw := range variables {
		value, ok := st.resolve(raw)
		if !ok {
			return fn, fmt.Errorf("%s: cannot resolve %s's environment variable %s: %s", st.name, name, key, compactJSON(raw))
		}
		if opts.HandlerEnv != "" && key == opts.HandlerEnv {
			fn.Handler = value
		}
		if opts.DropEnv != nil && opts.DropEnv.MatchString(key) {
			continue
		}
		fn.Environment = append(fn.Environment, envVar{key, toLocalQueueURL(value)})
	}
	slices.SortFunc(fn.Environment, func(a, b envVar) int { return coll.CompareString(a.key, b.key) })
	if fn.Handler == "" {
		handler, err := st.handler(r, opts)
		if err != nil {
			return fn, fmt.Errorf("%s: %s (%s) %w", st.name, name, r.id, err)
		}
		fn.Handler = handler
	}
	return fn, nil
}

// handler is a function's handler relative to the repository: Lambda's
// Handler (or, for an image, the command) inside the code's asset directory.
// An image's command is relative to its task root, where the Dockerfile may
// copy the asset directory anywhere: a per-function bundle often goes under
// the command's own directory. When the asset directory does not hold the
// command's module, the command is taken relative to the repository, which
// localaws runs as the task root and whose build mirrors the image's layout.
func (st *stack) handler(r *resource, opts Options) (string, error) {
	handler, _ := r.props["Handler"].(string)
	image := false
	if handler == "" {
		if config, ok := r.props["ImageConfig"].(map[string]any); ok {
			if command, ok := config["Command"].([]any); ok && len(command) > 0 {
				handler, _ = command[0].(string)
				image = true
			}
		}
	}
	if handler == "" {
		if opts.HandlerEnv != "" {
			return "", fmt.Errorf("has no %s and no Handler to run locally", opts.HandlerEnv)
		}
		return "", errors.New("has no Handler to run locally")
	}
	if strings.HasPrefix(handler, "/") {
		// A wrapper's path inside the image, such as Datadog's.
		return "", fmt.Errorf("has the handler %q, a path inside its image (set manifest.synth.handlerEnv?)", handler)
	}
	dir := st.assetPath(r)
	if dir == "" {
		return "", fmt.Errorf("has code that is not an asset of this synth, so its handler %q cannot be found (set manifest.synth.handlerEnv?)", handler)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(st.dir, dir)
	}
	if image && opts.RepoRoot != "" && !moduleExists(dir, handler) {
		return handler, nil
	}
	if opts.RepoRoot != "" {
		dir = rel(opts.RepoRoot, dir)
	}
	return path.Join(filepath.ToSlash(dir), handler), nil
}

// moduleExists reports whether dir holds the handler's module, with any of
// the extensions the runtime loads.
func moduleExists(dir, handler string) bool {
	module := handler
	if i := strings.LastIndex(module, "."); i >= 0 {
		module = module[:i]
	}
	for _, extension := range []string{".js", ".mjs", ".cjs"} {
		if info, err := os.Stat(filepath.Join(dir, filepath.FromSlash(module)+extension)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func rel(base, target string) string {
	if r, err := filepath.Rel(base, target); err == nil {
		return r
	}
	return target
}

// assetPath is the source of a function's code asset: from the asset
// metadata CDK adds, or else the stack's asset manifest.
func (st *stack) assetPath(r *resource) string {
	if p, ok := r.metadata["aws:asset:path"].(string); ok && p != "" {
		return p
	}
	code, _ := r.props["Code"].(map[string]any)
	if key, ok := code["S3Key"].(string); ok {
		if f, ok := st.assets.Files[strings.TrimSuffix(key, path.Ext(key))]; ok {
			return f.Source.Path
		}
	}
	// An image's tag is its asset hash; the URI is usually an Fn::Sub.
	uri, ok := code["ImageUri"].(string)
	if sub, isSub := code["ImageUri"].(map[string]any); isSub {
		uri, ok = sub["Fn::Sub"].(string)
	}
	if ok {
		if i, ok := st.assets.DockerImages[uri[strings.LastIndex(uri, ":")+1:]]; ok {
			return i.Source.Directory
		}
	}
	return ""
}

func (st *stack) eventSourceMapping(r *resource) (EventSourceMapping, bool, error) {
	var esm EventSourceMapping
	sourceARN, ok := st.resolve(r.props["EventSourceArn"])
	if !ok {
		if t := st.referencedType(r.props["EventSourceArn"]); t != "" && t != "AWS::SQS::Queue" {
			return esm, false, nil
		}
		return esm, false, fmt.Errorf("%s: cannot resolve event source mapping %s's source", st.name, r.id)
	}
	queue, ok := sqsNameFromARN(sourceARN)
	if !ok {
		return esm, false, nil
	}
	fn, ok := st.resolve(r.props["FunctionName"])
	if !ok {
		return esm, false, fmt.Errorf("%s: cannot resolve event source mapping %s's function", st.name, r.id)
	}
	if name, ok := lambdaNameFromARN(fn); ok {
		fn = name
	}
	esm = EventSourceMapping{
		Queue:                    queue,
		Function:                 fn,
		BatchSize:                numberOr(r.props["BatchSize"], 10),
		MaxBatchingWindowSeconds: numberOr(r.props["MaximumBatchingWindowInSeconds"], 0),
	}
	if scaling, ok := r.props["ScalingConfig"].(map[string]any); ok {
		esm.MaxConcurrency = number(scaling["MaximumConcurrency"])
	}
	if types, ok := r.props["FunctionResponseTypes"].([]any); ok {
		esm.ReportBatchItemFailures = slices.Contains(types, any("ReportBatchItemFailures"))
	}
	return esm, true, nil
}

func (st *stack) rule(r *resource) (Rule, bool) {
	rule := Rule{Stack: st.name, Targets: []RuleTarget{}, EventPattern: json.RawMessage("null")}
	targets, _ := r.props["Targets"].([]any)
	for _, t := range targets {
		target, ok := t.(map[string]any)
		if !ok {
			continue
		}
		arn, ok := st.resolve(target["Arn"])
		if !ok {
			continue
		}
		var out RuleTarget
		if fn, ok := lambdaNameFromARN(arn); ok {
			out.Function = &fn
		}
		if q, ok := sqsNameFromARN(arn); ok {
			out.Queue = &q
		}
		if out.Function == nil && out.Queue == nil {
			continue // SNS and the like stay in AWS
		}
		if input, ok := target["Input"].(string); ok {
			out.Input = &input
		}
		rule.Targets = append(rule.Targets, out)
	}
	if len(rule.Targets) == 0 {
		return rule, false
	}
	switch name, ok := r.props["Name"].(string); {
	case ok:
		rule.Name = name
	case constructName(r) != "":
		rule.Name = constructName(r)
	default:
		rule.Name = r.id
	}
	if s, ok := r.props["ScheduleExpression"].(string); ok {
		rule.Schedule = &s
	}
	if raw, ok := r.rawProps["EventPattern"]; ok {
		rule.EventPattern = raw
	}
	return rule, true
}

// constructName is the id a resource was declared with: the last segment
// of its construct path, leaving out "Resource".
func constructName(r *resource) string {
	p, _ := r.metadata["aws:cdk:path"].(string)
	segments := slices.DeleteFunc(strings.Split(p, "/"), func(s string) bool { return s == "Resource" })
	if p == "" || len(segments) == 0 {
		return ""
	}
	return segments[len(segments)-1]
}

func (st *stack) ofType(t string) []*resource {
	var out []*resource
	for i := range st.resources {
		if st.resources[i].Type == t {
			out = append(out, &st.resources[i])
		}
	}
	return out
}

// referencedType is the type of the resource a Ref or Fn::GetAtt names.
func (st *stack) referencedType(v any) string {
	m, _ := v.(map[string]any)
	id, _ := m["Ref"].(string)
	if parts, ok := m["Fn::GetAtt"].([]any); ok && len(parts) > 0 {
		id, _ = parts[0].(string)
	}
	if s, ok := m["Fn::GetAtt"].(string); ok {
		id, _, _ = strings.Cut(s, ".")
	}
	if r := st.byID[id]; r != nil {
		return r.Type
	}
	return ""
}

func number(v any) *int64 {
	n, ok := v.(json.Number)
	if !ok {
		return nil
	}
	i, err := n.Int64()
	if err != nil {
		f, err := n.Float64()
		if err != nil {
			return nil
		}
		i = int64(f)
	}
	return &i
}

func numberOr(v any, fallback int64) int64 {
	if n := number(v); n != nil {
		return *n
	}
	return fallback
}

func compactJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

// queueURLMarker is a queue URL localaws replaces with its own at startup.
func queueURLMarker(name string) string { return "localaws:sqs-url:" + name }

var (
	realQueueURL = regexp.MustCompile(`^https://sqs\.[a-z0-9-]+\.amazonaws\.com/\d+/(.+)$`)
	sqsARN       = regexp.MustCompile(`^arn:aws:sqs:[a-z0-9-]+:\d+:(.+)$`)
	lambdaARN    = regexp.MustCompile(`^arn:aws:lambda:[a-z0-9-]+:\d+:function:([^:]+)$`)
	s3ARN        = regexp.MustCompile(`^arn:aws:s3:::([^/*]+)(/.*)?$`)
)

func toLocalQueueURL(value string) string {
	if m := realQueueURL.FindStringSubmatch(value); m != nil {
		return queueURLMarker(m[1])
	}
	return value
}

// sqsNameFromARN leaves out wildcards: a grant on "queue-*" names no queue.
func sqsNameFromARN(arn string) (string, bool) {
	m := sqsARN.FindStringSubmatch(arn)
	if m == nil || strings.ContainsAny(m[1], "*?") {
		return "", false
	}
	return m[1], true
}

func lambdaNameFromARN(arn string) (string, bool) {
	if m := lambdaARN.FindStringSubmatch(arn); m != nil {
		return m[1], true
	}
	return "", false
}

func s3BucketFromARN(arn string) (string, bool) {
	if m := s3ARN.FindStringSubmatch(arn); m != nil {
		return m[1], true
	}
	return "", false
}
