// Package config loads localaws.json (the project's settings) and the
// manifest that describes its functions (see MANIFEST.md).
package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/semper-aviation/localaws/internal/fragment"
	"github.com/semper-aviation/localaws/internal/increase"
	"github.com/semper-aviation/localaws/internal/traces"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/replay"
	"github.com/semper-aviation/localaws/internal/scenarios"
)

// ManifestSchemaVersion is the manifest format this localaws reads.
const ManifestSchemaVersion = 1

// DefaultIdleEnvironmentMinutes is how long a warm Lambda environment may wait
// for an event before it is recycled, when idleEnvironmentMinutes is not set.
// Lambda reclaims idle environments after minutes too.
const DefaultIdleEnvironmentMinutes = 10

// Manifest describes the functions and the resources around them; a
// project generates it from its infrastructure code (see MANIFEST.md).
type Manifest struct {
	SchemaVersion       int                  `json:"schemaVersion"`
	Environment         string               `json:"environment"`
	Functions           []Function           `json:"functions"`
	Queues              []Queue              `json:"queues"`
	EventSourceMappings []EventSourceMapping `json:"eventSourceMappings"`
	Rules               []Rule               `json:"rules"`
	Buckets             []Bucket             `json:"buckets"`
}

type Function struct {
	Name                string            `json:"name"`
	Stack               string            `json:"stack"`
	Handler             string            `json:"handler"`
	TimeoutSeconds      int               `json:"timeoutSeconds"`
	MemoryMB            int               `json:"memoryMB"`
	ReservedConcurrency *int              `json:"reservedConcurrency"`
	FunctionURL         bool              `json:"functionUrl"`
	Environment         map[string]string `json:"environment"`
}

type Queue struct {
	Name                      string `json:"name"`
	Fifo                      bool   `json:"fifo"`
	VisibilityTimeoutSeconds  int    `json:"visibilityTimeoutSeconds"`
	ContentBasedDeduplication bool   `json:"contentBasedDeduplication"`
	DeadLetterQueue           string `json:"deadLetterQueue"`
	MaxReceiveCount           int    `json:"maxReceiveCount"`
	External                  bool   `json:"external"`
}

type EventSourceMapping struct {
	Queue                    string `json:"queue"`
	Function                 string `json:"function"`
	BatchSize                int    `json:"batchSize"`
	MaxConcurrency           *int   `json:"maxConcurrency"`
	MaxBatchingWindowSeconds int    `json:"maxBatchingWindowSeconds"`
	ReportBatchItemFailures  bool   `json:"reportBatchItemFailures"`
}

type Rule struct {
	Name         string          `json:"name"`
	Stack        string          `json:"stack"`
	Schedule     string          `json:"schedule"`
	EventPattern json.RawMessage `json:"eventPattern"`
	Targets      []RuleTarget    `json:"targets"`
}

type RuleTarget struct {
	Function string  `json:"function"`
	Queue    string  `json:"queue"`
	Input    *string `json:"input"`
}

type Bucket struct {
	Name        string `json:"name"`
	EventBridge bool   `json:"eventBridge"`
	External    bool   `json:"external"`
}

// ManifestSource is where the manifest comes from: a file the project
// generates, or a CDK synth localaws runs and reads itself.
type ManifestSource struct {
	// Path is the file: the configured one, resolved against localaws.json's
	// directory, or for a synth the copy built in the data directory.
	Path  string
	Synth *Synth
}

// Synth builds the manifest from a CDK app's CloudFormation templates.
type Synth struct {
	// Command runs in repoRoot and writes a cloud assembly; {out} in it is
	// replaced with a directory under dataDir.
	Command string `json:"command"`
	// Dir is where the templates are, relative to repoRoot; {out} (the
	// default) is the directory the command was given.
	Dir string `json:"dir"`
	// HandlerEnv names a variable holding a function's handler, for
	// functions whose Handler is a wrapper's.
	HandlerEnv string `json:"handlerEnv"`
	// DropEnv is a regular expression for variables only deployed functions
	// need, left out of the manifest.
	DropEnv string `json:"dropEnv"`
	// Environment is the manifest's environment.
	Environment string `json:"environment"`
	// Stacks is a glob on stack names; empty reads every stack.
	Stacks string `json:"stacks"`
}

// SynthOut is the placeholder for the synth's output directory.
const SynthOut = "{out}"

func (m *ManifestSource) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &m.Path); err == nil {
		return nil
	}
	var source struct {
		Synth *Synth `json:"synth"`
	}
	if err := decodeStrict(raw, &source); err != nil {
		return fmt.Errorf(`manifest must be a path or { "synth": { "command": ... } }: %w`, err)
	}
	if source.Synth == nil {
		return errors.New(`manifest must be a path or { "synth": { "command": ... } }`)
	}
	m.Synth = source.Synth
	return nil
}

// check validates the synth settings and fills the default dir.
func (s *Synth) check(manifestCommand string) error {
	if manifestCommand != "" {
		return errors.New("manifestCommand is for a manifest file; manifest.synth builds the manifest itself")
	}
	if s.Dir == "" {
		s.Dir = SynthOut
	}
	switch {
	case s.Command == "" && strings.Contains(s.Dir, SynthOut):
		return errors.New("manifest.synth needs a command (or a dir of templates that already exist)")
	case s.Command != "" && strings.Contains(s.Dir, SynthOut) && !strings.Contains(s.Command, SynthOut):
		return errors.New("manifest.synth.command must write its output to {out} (e.g. `cdk synth -o {out}`), or set dir to where it writes")
	}
	if _, err := regexp.Compile(s.DropEnv); err != nil {
		return fmt.Errorf("manifest.synth.dropEnv: %w", err)
	}
	if _, err := path.Match(s.Stacks, ""); err != nil {
		return fmt.Errorf("manifest.synth.stacks %q: %w", s.Stacks, err)
	}
	return nil
}

// Local is localaws.json. Relative paths resolve against the file's directory
// (manifest, repoRoot, dataDir) or the repository root (envFiles, watch).
type Local struct {
	Port int `json:"port"`
	// Listen is the address the server binds (default 127.0.0.1); 0.0.0.0
	// lets other containers reach it. LOCALAWS_LISTEN overrides it.
	Listen string `json:"listen"`
	// URL is how code and the CLI reach the server, for endpoints, queue URLs
	// and the intercept preload (default http://127.0.0.1:<port>), e.g.
	// http://localaws:4566 under Docker Compose. LOCALAWS_URL overrides it.
	URL string `json:"url"`
	// LocalHosts are other host names that count as this machine when
	// localaws posts webhooks, such as the API's Compose service name.
	// LOCALAWS_LOCAL_HOSTS (comma-separated) adds to them.
	LocalHosts                  []string                    `json:"localHosts"`
	Manifest                    ManifestSource              `json:"manifest"`
	RepoRoot                    string                      `json:"repoRoot"`
	DataDir                     string                      `json:"dataDir"`
	AccountID                   string                      `json:"accountId"`
	Region                      string                      `json:"region"`
	Node                        string                      `json:"node"`
	NodeArgs                    []string                    `json:"nodeArgs"`
	EnvFiles                    []string                    `json:"envFiles"`
	FunctionEnv                 map[string]*string          `json:"functionEnv"`
	FunctionOverrides           map[string]FunctionOverride `json:"functionOverrides"`
	QueueURLEnv                 map[string]string           `json:"queueUrlEnv"`
	AWSCredentials              string                      `json:"awsCredentials"`
	FreezeIdleFunctions         *bool                       `json:"freezeIdleFunctions"`
	IdleEnvironmentMinutes      *float64                    `json:"idleEnvironmentMinutes"`
	Watch                       []string                    `json:"watch"`
	Schedules                   Schedules                   `json:"schedules"`
	AsyncRetryDelaysSeconds     []int                       `json:"asyncRetryDelaysSeconds"`
	SQSFailureVisibilitySeconds *int                        `json:"sqsFailureVisibilitySeconds"`
	FunctionConcurrency         int                         `json:"functionConcurrency"`
	Postgres                    Postgres                    `json:"postgres"`
	ExtraQueues                 []Queue                     `json:"extraQueues"`
	ExtraBuckets                []Bucket                    `json:"extraBuckets"`
	Secrets                     map[string]json.RawMessage  `json:"secrets"`
	HookURLEnv                  map[string]string           `json:"hookUrlEnv"`
	EnvDefaults                 map[string]string           `json:"envDefaults"`
	ServiceURLEnv               map[string]string           `json:"serviceUrlEnv"`
	Webhooks                    map[string]WebhookTarget    `json:"webhooks"`
	AppEnvFile                  string                      `json:"appEnvFile"`
	BuildCommand                string                      `json:"buildCommand"`
	ManifestCommand             string                      `json:"manifestCommand"`
	Doctor                      Doctor                      `json:"doctor"`
	Guard                       Guard                       `json:"guard"`
	Slack                       Slack                       `json:"slack"`
	HubSpot                     HubSpot                     `json:"hubspot"`
	Hooks                       map[string]Hook             `json:"hooks"`
	Twilio                      Twilio                      `json:"twilio"`
	Stripe                      Stripe                      `json:"stripe"`
	Nylas                       Nylas                       `json:"nylas"`
	// Fragment is what the Fragment workspace holds before the code runs:
	// users and external accounts it never creates itself.
	Fragment fragment.Seed `json:"fragment"`
	// Increase is what the Increase group holds before the code runs; ids
	// may name env variables (${VAR}).
	Increase increase.Seed `json:"increase"`
	// Traces says how many caught traces are kept.
	Traces traces.Options           `json:"traces"`
	Replay map[string]ReplayService `json:"replay"`
	// ScenarioSource is the scenarios section as written; Load fills
	// Scenarios from it.
	ScenarioSource ScenarioSource `json:"scenarios"`
	Scenarios      scenarios.Set  `json:"-"`
	Intercept      *Intercept     `json:"intercept"`
	S3             S3             `json:"s3"`
	Path           string         `json:"-"`
}

// ScenarioSource is the scenarios section: an object of scenarios by name,
// or a directory or glob (relative to localaws.json) of JSON files holding
// one scenario each, named by the file.
type ScenarioSource struct {
	Inline scenarios.Set
	Files  string
}

func (src *ScenarioSource) UnmarshalJSON(raw []byte) error {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '"' {
		return src.Inline.UnmarshalJSON(raw)
	}
	if err := json.Unmarshal(raw, &src.Files); err != nil {
		return err
	}
	if src.Files == "" {
		return errors.New("scenarios: an empty string names no files")
	}
	return nil
}

// load reads the scenarios, from the files the section names if it does.
func (src ScenarioSource) load(dir string) (scenarios.Set, error) {
	if src.Files == "" {
		if err := src.Inline.Validate(); err != nil {
			return nil, err
		}
		return src.Inline, nil
	}
	pattern := resolveFrom(dir, src.Files)
	info, statErr := os.Stat(pattern)
	isDir := statErr == nil && info.IsDir()
	if isDir {
		pattern = filepath.Join(pattern, "*.json")
	}
	files, err := filepath.Glob(pattern)
	if err != nil {
		return nil, fmt.Errorf("scenarios %q: %w", src.Files, err)
	}
	if len(files) == 0 && !isDir {
		return nil, fmt.Errorf("scenarios %q matches no files", src.Files)
	}
	var set scenarios.Set
	from := map[string]string{}
	for _, file := range files {
		if info, err := os.Stat(file); err != nil || info.IsDir() {
			continue
		}
		shown := file
		if rel, err := filepath.Rel(dir, file); err == nil {
			shown = rel
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		s, err := scenarios.Parse(name, stripLineComments(raw))
		if err != nil {
			return nil, fmt.Errorf("scenario file %s: %w", shown, err)
		}
		if other, dup := from[name]; dup {
			return nil, fmt.Errorf("scenario files %s and %s are both called %s", other, shown, name)
		}
		from[name] = shown
		if err := s.Validate(); err != nil {
			return nil, fmt.Errorf("scenario file %s: %w", shown, err)
		}
		set = append(set, s)
	}
	return set, nil
}

// WebhookTarget is the function that receives a provider's webhooks and
// the variables in its environment that hold what signing needs. A provider
// whose webhooks reach an API route (Plaid) has a URL instead, or a urlEnv
// the env files or the environment set, which wins over url when set.
type WebhookTarget struct {
	Function         string `json:"function"`
	SecretEnv        string `json:"secretEnv"`
	URLEnv           string `json:"urlEnv"`
	AuthorizationEnv string `json:"authorizationEnv"`
	URL              string `json:"url"`
	// MetadataFields are the metadata keys the simulator asks for (a
	// Checkout.com payment's).
	MetadataFields []string `json:"metadataFields"`
}

// Doctor lists what `localaws doctor` checks for staleness.
type Doctor struct {
	Builds          []BuildCheck `json:"builds"`
	ManifestSources []string     `json:"manifestSources"`
}

// BuildCheck compares a source tree with its build output.
type BuildCheck struct {
	Name    string `json:"name"`
	Sources string `json:"sources"`
	Output  string `json:"output"`
	Fix     string `json:"fix"`
}

// ServiceFake is where the server serves a fake.
type ServiceFake struct {
	// Mount is the path the fake is served under; an intercepted request
	// keeps its own path after it.
	Mount string
	// API follows Mount in the base URL serviceUrlEnv sets, for an SDK
	// whose base URL includes the API's path (Slack's ends in /api/).
	API string
}

// URLPath is the path of the fake's base URL, for serviceUrlEnv.
func (f ServiceFake) URLPath() string { return f.Mount + f.API }

// ServiceFakes are the fakes by name: what serviceUrlEnv and
// intercept.hosts may name. The one list, so a fake added here is routed by
// both.
var ServiceFakes = map[string]ServiceFake{
	"sendgrid": {},
	"stripe":   {},
	"slack":    {Mount: "/_slack", API: "/api/"},
	"twilio":   {Mount: "/_twilio"},
	"hubspot":  {Mount: "/_hubspot"},
	"push":     {Mount: "/_push"},
	"nylas":    {Mount: "/_nylas"},
	"persona":  {Mount: "/_persona"},
	"plaid":    {Mount: "/_plaid"},
	// Fragment's token endpoint, Billing API (/billing) and Ledger API
	// (/graphql), all hosts in one.
	"fragment": {Mount: "/_fragment"},
	// Increase's API (both api. and sandbox.increase.com), simulations included.
	"increase": {Mount: "/_increase"},
	// Checkout.com's unified payments API (*.api.sandbox.checkout.com and
	// api.checkout.com alike): Flow sessions, payments, cards.
	"checkout": {Mount: "/_checkout"},
	// OpenTelemetry trace exports over OTLP/HTTP (POST /v1/traces): Better
	// Stack's ingesting hosts, or any OTLP endpoint (serviceUrlEnv gives the
	// base URL an SDK appends /v1/traces to).
	"traces": {Mount: "/_traces"},
	// DineUp's catering API (beta.dineup.com/api/v1): flights, eligibility
	// and restaurants.
	"dineup": {Mount: "/_dineup", API: "/api/v1"},
	// Frankfurter's exchange rates (api.frankfurter.dev) from a fixed table;
	// its base URL ends in the API's version, as the live one does.
	"frankfurter": {Mount: "/_frankfurter", API: "/v1"},
	// OpenSearch's REST API (an Amazon OpenSearch domain,
	// *.es.amazonaws.com): indexes in memory, _bulk and _search.
	"opensearch": {Mount: "/_opensearch"},
	// Google's OAuth token endpoint; FCM's v1 API is under push.
	"google-oauth": {Mount: "/_google-oauth"},
	// The server's default route; the preload makes requests path-style.
	"s3": {},
}

// FakeMounts maps each fake to its Mount, for intercept.Targets.
func FakeMounts() map[string]string {
	out := make(map[string]string, len(ServiceFakes))
	for name, f := range ServiceFakes {
		out[name] = f.Mount
	}
	return out
}

// Guard waives production-guard rules by id.
type Guard struct {
	Allow []string `json:"allow"`
}

// Slack lists channels conversations.list reports.
type Slack struct {
	Channels []SlackChannel `json:"channels"`
	// Strict answers channel_not_found for channels not listed here.
	Strict bool `json:"strict"`
}

// SlackChannel is a channel name (and optional id). Member false makes
// posting answer not_in_channel; Archived makes it answer is_archived.
type SlackChannel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Member   *bool  `json:"member"`
	Archived bool   `json:"archived"`
}

// HubSpot configures the CRM fake.
type HubSpot struct {
	Strict            bool                              `json:"strict"`
	Properties        map[string]HubSpotProperty        `json:"properties"`
	AssociationTypes  map[string]HubSpotAssociationType `json:"associationTypes"`
	AssociationLabels map[int]string                    `json:"associationLabels"`
	Sync              *HubSpotSync                      `json:"sync"`
}

// HubSpotAssociationType is the unlabelled association type between two
// object types, keyed "<fromType>/<toType>", and its id from the other side,
// plus the pair's labelled types.
type HubSpotAssociationType struct {
	DefaultTypeID        int                       `json:"defaultTypeId"`
	InverseDefaultTypeID int                       `json:"inverseDefaultTypeId"`
	Labels               []HubSpotAssociationLabel `json:"labels"`
}

// HubSpotAssociationLabel is a labelled association type: its id from the
// pair's first type, and its id (and label, if it differs) from the other.
type HubSpotAssociationLabel struct {
	TypeID        int    `json:"typeId"`
	InverseTypeID int    `json:"inverseTypeId"`
	Label         string `json:"label"`
	InverseLabel  string `json:"inverseLabel"`
}

// HubSpotSync keeps the CRM fake and Postgres tables in step both ways, as
// StackSync does: the tables whose names start with Tables, found when the
// sync connects, and object and association tables listed by name ("table"
// in public, or "schema.table"), which override what is found.
type HubSpotSync struct {
	// Enabled defaults to true once the section is there.
	Enabled *bool `json:"enabled"`
	// ChangeLog is StackSync's change-log table ("schema.table"); empty
	// finds the one stacksync_logging.change_history_* table.
	ChangeLog      string `json:"changeLog"`
	PollIntervalMs int    `json:"pollIntervalMs"`
	// Tables is the prefix ("hs_", or "schema.hs_") of the tables to find.
	Tables string `json:"tables"`
	// Types maps a found table's name after the prefix, or an association
	// column's object ("flight_legs" for flight_legs_id), to its object type;
	// standard objects need none.
	Types map[string]string `json:"types"`
	// Properties renames found tables' columns: table → column → property.
	Properties map[string]map[string]string `json:"properties"`
	// Skip are found tables left out.
	Skip         []string                          `json:"skip"`
	Objects      map[string]HubSpotSyncObject      `json:"objects"`
	Associations map[string]HubSpotSyncAssociation `json:"associations"`
}

// HubSpotSyncObject maps a table to an object type. Columns are properties
// of the same name unless Properties renames them (column → property); Skip
// columns are not synced at all.
type HubSpotSyncObject struct {
	Type       string            `json:"type"`
	Properties map[string]string `json:"properties"`
	Skip       []string          `json:"skip"`
	Direction  string            `json:"direction"`
}

// HubSpotSyncAssociation maps a table to the associations between two object
// types. Rows hold the type id and label as read from From.
type HubSpotSyncAssociation struct {
	From        string `json:"from"`
	To          string `json:"to"`
	FromColumn  string `json:"fromColumn"`
	ToColumn    string `json:"toColumn"`
	TypeColumn  string `json:"typeColumn"`
	LabelColumn string `json:"labelColumn"`
	Direction   string `json:"direction"`
}

// SyncDirections are the values of a sync table's direction.
var SyncDirections = []string{"both", "toDatabase", "toHubSpot"}

// HubSpotProperty is a property definition, keyed "<objectType>/<name>".
type HubSpotProperty struct {
	Label     string          `json:"label"`
	Type      string          `json:"type"`
	FieldType string          `json:"fieldType"`
	Options   []HubSpotOption `json:"options"`
}

// HubSpotOption is an enumeration option.
type HubSpotOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// check validates the sync section and fills its defaults.
func (s *HubSpotSync) check() error {
	if s == nil {
		return nil
	}
	if s.PollIntervalMs < 0 {
		return errors.New("pollIntervalMs must be positive")
	}
	if s.PollIntervalMs == 0 {
		s.PollIntervalMs = 500
	}
	if s.ChangeLog != "" && strings.Count(s.ChangeLog, ".") != 1 {
		return fmt.Errorf("changeLog %q must be \"schema.table\"", s.ChangeLog)
	}
	if s.Tables == "" && (len(s.Types) > 0 || len(s.Properties) > 0 || len(s.Skip) > 0) {
		return errors.New("tables: types, properties and skip apply to the tables found by prefix; set tables (e.g. \"hs_\")")
	}
	if s.Tables != "" {
		schema, prefix, qualified := strings.Cut(s.Tables, ".")
		if !qualified {
			schema, prefix = "public", s.Tables
		}
		if schema == "" || prefix == "" || strings.Contains(prefix, ".") {
			return fmt.Errorf("tables %q must be a table-name prefix, \"hs_\" or \"schema.hs_\"", s.Tables)
		}
	}
	for name, typ := range s.Types {
		if name == "" || typ == "" {
			return fmt.Errorf("types.%s needs an object type", name)
		}
	}
	for table := range s.Properties {
		if _, ok := s.Objects[table]; ok {
			return fmt.Errorf("properties.%s: objects.%s is listed, so give it its properties there", table, table)
		}
	}
	checkDirection := func(where, d string) error {
		if d != "" && !slices.Contains(SyncDirections, d) {
			return fmt.Errorf("%s.direction is %q; use %s", where, d, strings.Join(SyncDirections, ", "))
		}
		return nil
	}
	for table, o := range s.Objects {
		if o.Type == "" {
			return fmt.Errorf("objects.%s needs a type (the HubSpot object type it mirrors)", table)
		}
		if err := checkDirection("objects."+table, o.Direction); err != nil {
			return err
		}
	}
	for table, a := range s.Associations {
		if _, dup := s.Objects[table]; dup {
			return fmt.Errorf("%s is in both objects and associations", table)
		}
		if a.From == "" || a.To == "" || a.FromColumn == "" || a.ToColumn == "" {
			return fmt.Errorf("associations.%s needs from, to, fromColumn and toColumn", table)
		}
		if err := checkDirection("associations."+table, a.Direction); err != nil {
			return err
		}
		if a.TypeColumn == "" {
			a.TypeColumn = "association_type_id"
		}
		if a.LabelColumn == "" {
			a.LabelColumn = "association_label"
		}
		s.Associations[table] = a
	}
	return nil
}

// Hook is what a webhook catcher answers.
type Hook struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

// Twilio configures the SMS fake.
type Twilio struct {
	AutoStatusCallbacks bool `json:"autoStatusCallbacks"`
}

// Stripe configures the Stripe fake.
type Stripe struct {
	AutoWebhooks bool `json:"autoWebhooks"`
}

// Nylas configures the Nylas fake: the mailboxes (grants) it starts with,
// the application id its notifications carry, and how a send behaves.
// Composing mail to an address with no grant creates one.
type Nylas struct {
	ApplicationID string       `json:"applicationId"`
	Grants        []NylasGrant `json:"grants"`
	Send          NylasSend    `json:"send"`
	// Applications are the Nylas applications by id, for what differs from
	// one to the next. The application of applicationId may be listed too.
	Applications map[string]NylasApplication `json:"applications"`
}

// NylasApplication is one Nylas application: where the notifications about
// its grants go when that is not webhooks.nylas, and whether its sends may
// carry tracking_options (a trial application's may not, the default).
type NylasApplication struct {
	// Function receives the application's notifications, signed with the
	// value of SecretEnv in its environment. When that value is JSON keyed
	// by application id ({"<id>": {"webhookSecret": "…"}}, as a callback
	// that serves several applications keeps its secrets), the
	// application's webhookSecret signs. Empty: webhooks.nylas.
	Function  string `json:"function"`
	SecretEnv string `json:"secretEnv"`
	Tracking  bool   `json:"tracking"`
}

// NylasGrant is a connected mailbox. Provider is google (the default),
// microsoft or imap, which decides the folder ids. Scope is what the
// mailbox consented to, as Nylas lists it (bare names are given the
// provider's prefix); left out, the grant gets the scopes an operator
// sign-in asks for, and [] gives it none. GrantStatus is valid (the
// default) or invalid, an expired grant. ApplicationID is the application
// the grant belongs to: nylas.applicationId when empty, else that or a key
// of nylas.applications.
type NylasGrant struct {
	GrantID       string   `json:"grantId"`
	Email         string   `json:"email"`
	Name          string   `json:"name"`
	Provider      string   `json:"provider"`
	Scope         []string `json:"scope"`
	GrantStatus   string   `json:"grantStatus"`
	ApplicationID string   `json:"applicationId"`
}

// NylasSend is how POST /v3/grants/{grant}/messages/send behaves: how
// long it takes (what Nylas took live: 1.5 s, 6 s with an attachment), how
// long after it the Sent copy's message.created arrives (about 2 s live),
// and whether a message.updated follows it, as the copy moving from the
// Outbox to Sent produces. A nil duration takes the default.
type NylasSend struct {
	LatencySeconds           *float64 `json:"latencySeconds"`
	AttachmentLatencySeconds *float64 `json:"attachmentLatencySeconds"`
	CopyDelaySeconds         *float64 `json:"copyDelaySeconds"`
	CopyUpdated              bool     `json:"copyUpdated"`
}

// ReplayService configures one recorded partner API, keyed by the env var
// that holds its base URL, or by a name of its own when Hosts route to it.
type ReplayService struct {
	Upstream  string `json:"upstream"`
	Mode      string `json:"mode"`
	MatchBody *bool  `json:"matchBody"`
	// SigV4 names the AWS service to sign for (e.g. "bedrock").
	SigV4 string `json:"sigv4"`
	// Hosts are the host patterns intercept routes to this service; a
	// service with hosts is not an env var.
	Hosts []string `json:"hosts"`
}

// Intercept routes the outbound HTTP of functions and of commands started
// with `localaws run` by host name (see the README's "Running your app under
// localaws").
type Intercept struct {
	// Hosts maps a host pattern (exact, or with "*" labels), optionally with
	// a path prefix, to a fake, hook:<name>, replay:<service>, allow or block.
	Hosts map[string]string `json:"hosts"`
	// Unknown is what happens to any other host: allow, warn (the default)
	// or block.
	Unknown string `json:"unknown"`
	// AWS routes AWS service hosts to localaws's emulators (default true).
	AWS *bool `json:"aws"`
	// RewriteResponses rewrites URL prefixes in the bodies the process
	// serves; values may name env vars as ${VAR}.
	RewriteResponses []intercept.Rewrite `json:"rewriteResponses"`
}

// RoutesAWS reports whether AWS hosts go to localaws.
func (i *Intercept) RoutesAWS() bool { return i != nil && (i.AWS == nil || *i.AWS) }

// S3 configures local S3.
type S3 struct {
	// Fallback maps a bucket to its public URL: a read of a key the bucket
	// lacks locally is redirected (a browser) or fetched (server code) from
	// there. Both may name env vars as ${VAR}.
	Fallback map[string]string `json:"fallback"`
}

type FunctionOverride struct {
	Env      map[string]*string `json:"env"`
	Disabled bool               `json:"disabled"`
	// AWSCredentials overrides the top-level setting for one function.
	AWSCredentials string `json:"awsCredentials"`
}

type Schedules struct {
	Enabled bool     `json:"enabled"`
	Only    []string `json:"only"`
}

type Postgres struct {
	// Enabled defaults to true; serve --no-postgres turns it off for a run.
	Enabled              *bool    `json:"enabled"`
	URL                  string   `json:"url"`
	AllowedHosts         []string `json:"allowedHosts"`
	PendingMaxAgeMinutes int      `json:"pendingMaxAgeMinutes"`
	// ExternalFunctions exist in AWS but not in this project's manifest;
	// triggers may invoke them (recorded as unrouted) without raising.
	ExternalFunctions []string `json:"externalFunctions"`
	// Immediate records trigger invocations through dblink so they are
	// delivered before the write commits and survive a rollback, as on RDS.
	Immediate bool `json:"immediate"`
}

// Load reads localaws.json at path and the manifest it points to.
func Load(path string) (*Local, *Manifest, error) {
	return load(path, true)
}

// LoadLocal reads and checks localaws.json alone, for commands that do not
// need the manifest (or, for a synth, build it first).
func LoadLocal(path string) (*Local, error) {
	local, _, err := load(path, false)
	return local, err
}

func load(path string, withManifest bool) (*Local, *Manifest, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, nil, err
	}
	raw = stripLineComments(raw)
	if overlays, ok := os.LookupEnv("LOCALAWS_OVERLAY"); ok && overlays != "" {
		if raw, err = applyOverlays(raw, filepath.SplitList(overlays)); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", abs, err)
		}
	}
	local := &Local{}
	if err := decodeStrict(raw, local); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", abs, err)
	}
	local.Path = abs
	if err := local.applyEnv(os.LookupEnv); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", abs, err)
	}
	local.applyDefaults()
	dir := filepath.Dir(abs)
	local.Manifest.Path = resolveFrom(dir, local.Manifest.Path)
	local.RepoRoot = resolveFrom(dir, local.RepoRoot)
	local.DataDir = resolveFrom(dir, local.DataDir)
	if s := local.Manifest.Synth; s != nil {
		if err := s.check(local.ManifestCommand); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", abs, err)
		}
		local.Manifest.Path = filepath.Join(local.DataDir, "manifest.json")
	}

	for name, o := range local.FunctionOverrides {
		if o.AWSCredentials != "" && o.AWSCredentials != "dummy" && o.AWSCredentials != "inherit" {
			return nil, nil, fmt.Errorf("%s: functionOverrides.%s.awsCredentials must be dummy or inherit", abs, name)
		}
	}
	for envVar, fake := range local.ServiceURLEnv {
		if _, ok := ServiceFakes[fake]; !ok {
			return nil, nil, fmt.Errorf("%s: serviceUrlEnv.%s names unknown fake %q", abs, envVar, fake)
		}
	}
	for envVar := range local.ServiceURLEnv {
		// Both would set the variable, and which wins is not obvious.
		if _, ok := local.Replay[envVar]; ok {
			return nil, nil, fmt.Errorf("%s: %s is in both serviceUrlEnv and replay; keep one", abs, envVar)
		}
	}
	seenGrants := map[string]bool{}
	for i, g := range local.Nylas.Grants {
		if g.GrantID == "" || g.Email == "" {
			return nil, nil, fmt.Errorf("%s: nylas.grants[%d] needs a grantId and an email", abs, i)
		}
		if p := g.Provider; p != "" && p != "google" && p != "microsoft" && p != "imap" {
			return nil, nil, fmt.Errorf("%s: nylas.grants[%d].provider must be google, microsoft or imap", abs, i)
		}
		if st := g.GrantStatus; st != "" && st != "valid" && st != "invalid" {
			return nil, nil, fmt.Errorf("%s: nylas.grants[%d].grantStatus must be valid or invalid", abs, i)
		}
		if app := g.ApplicationID; app != "" && app != local.Nylas.ApplicationID && !(local.Nylas.ApplicationID == "" && app == "localaws") {
			if _, ok := local.Nylas.Applications[app]; !ok {
				return nil, nil, fmt.Errorf("%s: nylas.grants[%d].applicationId %q is neither nylas.applicationId nor in nylas.applications", abs, i, app)
			}
		}
		for _, key := range []string{g.GrantID, strings.ToLower(g.Email)} {
			if seenGrants[key] {
				return nil, nil, fmt.Errorf("%s: nylas.grants lists %s twice", abs, key)
			}
			seenGrants[key] = true
		}
	}
	for id, app := range local.Nylas.Applications {
		if id == "" {
			return nil, nil, fmt.Errorf("%s: nylas.applications has an empty application id", abs)
		}
		if (app.Function == "") != (app.SecretEnv == "") {
			return nil, nil, fmt.Errorf("%s: nylas.applications.%s needs both function and secretEnv, or neither (its notifications then go to webhooks.nylas)", abs, id)
		}
	}
	for name, v := range map[string]*float64{"latencySeconds": local.Nylas.Send.LatencySeconds, "attachmentLatencySeconds": local.Nylas.Send.AttachmentLatencySeconds, "copyDelaySeconds": local.Nylas.Send.CopyDelaySeconds} {
		if v != nil && *v < 0 {
			return nil, nil, fmt.Errorf("%s: nylas.send.%s cannot be negative", abs, name)
		}
	}
	for pair, t := range local.HubSpot.AssociationTypes {
		if from, to, ok := strings.Cut(pair, "/"); !ok || from == "" || to == "" || (t.DefaultTypeID <= 0 && len(t.Labels) == 0) {
			return nil, nil, fmt.Errorf("%s: hubspot.associationTypes.%s needs a \"<fromType>/<toType>\" key and a defaultTypeId or labels", abs, pair)
		}
		for i, l := range t.Labels {
			if l.TypeID <= 0 || l.InverseTypeID < 0 || l.Label == "" {
				return nil, nil, fmt.Errorf("%s: hubspot.associationTypes.%s.labels[%d] needs a typeId and a label", abs, pair, i)
			}
		}
	}
	if err := local.HubSpot.Sync.check(); err != nil {
		return nil, nil, fmt.Errorf("%s: hubspot.sync.%w", abs, err)
	}
	// Checked here, not when used: an unknown mode used to act like record
	// and call the real service.
	for name, r := range local.Replay {
		if err := replay.CheckMode(r.Mode); err != nil {
			return nil, nil, fmt.Errorf("%s: replay.%s.%w", abs, name, err)
		}
	}
	for name, h := range local.Hooks {
		if err := hooks.CheckStatus(h.Status); err != nil {
			return nil, nil, fmt.Errorf("%s: hooks.%s.%w", abs, name, err)
		}
	}
	if err := local.checkIntercept(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", abs, err)
	}
	if local.Scenarios, err = local.ScenarioSource.load(dir); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", abs, err)
	}
	if !withManifest {
		return local, nil, nil
	}
	manifest, err := LoadManifest(local)
	if err != nil {
		return nil, nil, err
	}
	return local, manifest, nil
}

// ErrManifestNotBuilt is LoadManifest's error when a synth manifest has not
// been built yet.
var ErrManifestNotBuilt = errors.New("the manifest is built from the CDK synth (manifest.synth) and has not been built yet: run `localaws manifest` (or `localaws serve`, which builds it)")

// LoadManifest reads the manifest localaws.json points to (for a synth, the
// last one built) and adds the extra queues and buckets.
func LoadManifest(local *Local) (*Manifest, error) {
	manifestRaw, err := os.ReadFile(local.Manifest.Path)
	if err != nil {
		if local.Manifest.Synth != nil && errors.Is(err, os.ErrNotExist) {
			return nil, ErrManifestNotBuilt
		}
		hint := ""
		if local.ManifestCommand != "" {
			hint = " (generate it with `" + local.ManifestCommand + "`)"
		}
		return nil, fmt.Errorf("reading manifest%s: %w", hint, err)
	}
	manifest := &Manifest{}
	if err := json.Unmarshal(manifestRaw, manifest); err != nil {
		return nil, fmt.Errorf("%s: %w", local.Manifest.Path, err)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return nil, fmt.Errorf("%s has manifest schema %d; this localaws reads schema %d — update localaws or regenerate the manifest", local.Manifest.Path, manifest.SchemaVersion, ManifestSchemaVersion)
	}
	manifest.Queues = append(manifest.Queues, local.ExtraQueues...)
	manifest.Buckets = append(manifest.Buckets, local.ExtraBuckets...)
	return manifest, nil
}

// Find walks up from the working directory to localaws.json (or
// tools/localaws/localaws.json), no further than the repository root, or
// the home directory outside a repository. The file runs commands, so one
// planted above them (in /tmp, say) must not be picked up.
func Find() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	stop := searchBoundary(dir)
	for {
		for _, candidate := range []string{
			filepath.Join(dir, "localaws.json"),
			filepath.Join(dir, "tools", "localaws", "localaws.json"),
		} {
			if _, err := os.Stat(candidate); err == nil {
				return candidate, nil
			}
		}
		parent := filepath.Dir(dir)
		if dir == stop || parent == dir {
			return "", fmt.Errorf("no localaws.json (or tools/localaws/localaws.json) between the working directory and %s; pass --config", stop)
		}
		dir = parent
	}
}

// searchBoundary is the nearest directory at or above dir holding .git; else
// the home directory when dir is inside it; else dir itself.
func searchBoundary(dir string) string {
	for d := dir; ; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	if home, err := os.UserHomeDir(); err == nil {
		if resolved, err := filepath.EvalSymlinks(home); err == nil {
			home = resolved
		}
		if rel, err := filepath.Rel(home, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return home
		}
	}
	return dir
}

// checkIntercept validates intercept, the replay services' hosts and the S3
// fallbacks: every target must exist.
func (l *Local) checkIntercept() error {
	known := intercept.Targets{
		Fakes: FakeMounts(),
		Hook: func(name string) bool {
			if _, ok := l.Hooks[name]; ok {
				return true
			}
			for _, hook := range l.HookURLEnv {
				if hook == name {
					return true
				}
			}
			return false
		},
		Replay: func(name string) bool { _, ok := l.Replay[name]; return ok },
	}
	claimed := map[string]string{}
	if i := l.Intercept; i != nil {
		if err := intercept.CheckUnknown(i.Unknown); err != nil {
			return fmt.Errorf("intercept.%w", err)
		}
		if i.Unknown == "" {
			i.Unknown = intercept.Warn
		}
		for key, target := range i.Hosts {
			if _, err := intercept.ParseTarget(key, target, known); err != nil {
				return fmt.Errorf("intercept.hosts.%s: %w", key, err)
			}
			claimed[key] = "intercept.hosts"
		}
		for n, r := range i.RewriteResponses {
			if err := intercept.CheckRewrite(r); err != nil {
				return fmt.Errorf("intercept.rewriteResponses[%d]: %w", n, err)
			}
		}
	}
	for name, r := range l.Replay {
		if len(r.Hosts) == 0 {
			continue
		}
		if l.Intercept == nil {
			return fmt.Errorf("replay.%s.hosts needs an intercept section (\"intercept\": {} turns it on)", name)
		}
		if r.Upstream == "" {
			return fmt.Errorf("replay.%s has hosts, so it needs an upstream (the real base URL)", name)
		}
		for _, key := range r.Hosts {
			if _, _, err := intercept.SplitPattern(key); err != nil {
				return fmt.Errorf("replay.%s.hosts: %w", name, err)
			}
			if other, dup := claimed[key]; dup {
				return fmt.Errorf("replay.%s.hosts and %s both route %s; keep one", name, other, key)
			}
			claimed[key] = "replay." + name + ".hosts"
		}
	}
	for bucket, public := range l.S3.Fallback {
		if bucket == "" {
			return errors.New("s3.fallback has an empty bucket name")
		}
		sample, _ := intercept.Expand(public, func(string) string { return "sample" })
		if !strings.HasPrefix(sample, "https://") && !strings.HasPrefix(sample, "http://") {
			return fmt.Errorf("s3.fallback.%s must be the bucket's public URL (https://…)", bucket)
		}
	}
	return nil
}

// applyEnv lets the environment override the settings that differ when
// localaws runs in a container rather than on the host.
func (l *Local) applyEnv(lookup func(string) (string, bool)) error {
	if v, ok := lookup("LOCALAWS_LISTEN"); ok && v != "" {
		l.Listen = v
	}
	if v, ok := lookup("LOCALAWS_URL"); ok && v != "" {
		l.URL = v
	}
	if v, ok := lookup("LOCALAWS_POSTGRES_URL"); ok && v != "" {
		l.Postgres.URL = v
	}
	if v, ok := lookup("LOCALAWS_LOCAL_HOSTS"); ok {
		for _, h := range strings.Split(v, ",") {
			if h = strings.TrimSpace(h); h != "" {
				l.LocalHosts = append(l.LocalHosts, h)
			}
		}
	}
	for i, h := range l.LocalHosts {
		l.LocalHosts[i] = strings.ToLower(h)
	}
	if l.URL != "" {
		u, err := url.Parse(l.URL)
		if err != nil || u.Scheme != "http" || u.Host == "" || (u.Path != "" && u.Path != "/") {
			return fmt.Errorf("url %q must be http://<host>:<port>", l.URL)
		}
		l.URL = strings.TrimSuffix(l.URL, "/")
	}
	return nil
}

func (l *Local) applyDefaults() {
	if l.Port == 0 {
		l.Port = 4566
	}
	if l.Listen == "" {
		l.Listen = "127.0.0.1"
	}
	if l.AccountID == "" {
		l.AccountID = "000000000000"
	}
	if l.Region == "" {
		l.Region = "us-east-2"
	}
	if l.Node == "" {
		l.Node = "node"
	}
	if l.RepoRoot == "" {
		l.RepoRoot = "../.."
	}
	if l.DataDir == "" {
		l.DataDir = ".data"
	}
	if l.AWSCredentials == "" {
		l.AWSCredentials = "dummy"
	}
	if l.FunctionConcurrency <= 0 {
		l.FunctionConcurrency = 1
	}
	if l.IdleEnvironmentMinutes == nil {
		ten := float64(DefaultIdleEnvironmentMinutes)
		l.IdleEnvironmentMinutes = &ten
	}
	if l.AsyncRetryDelaysSeconds == nil {
		l.AsyncRetryDelaysSeconds = []int{5, 10}
	}
	if len(l.Postgres.AllowedHosts) == 0 {
		l.Postgres.AllowedHosts = []string{"localhost", "127.0.0.1", "::1"}
	}
	if l.Postgres.Enabled == nil {
		on := true
		l.Postgres.Enabled = &on
	}
	if l.Postgres.PendingMaxAgeMinutes == 0 {
		l.Postgres.PendingMaxAgeMinutes = 15
	}
}

// SecretValues are the secrets GetSecretValue answers (the secrets section;
// a value may be a string or any JSON).
func (l *Local) SecretValues() map[string]string {
	values := map[string]string{}
	for name, raw := range l.Secrets {
		var str string
		if json.Unmarshal(raw, &str) == nil {
			values[name] = str
		} else {
			values[name] = string(raw)
		}
	}
	return values
}

// BaseURL is what SDK clients and the CLI use to reach the server.
func (l *Local) BaseURL() string {
	if l.URL != "" {
		return l.URL
	}
	return fmt.Sprintf("http://127.0.0.1:%d", l.Port)
}

// QueueURL is the local URL of an SQS queue.
func (l *Local) QueueURL(name string) string {
	return fmt.Sprintf("%s/%s/%s", l.BaseURL(), l.AccountID, name)
}

// RepoPath resolves a repo-relative path.
func (l *Local) RepoPath(p string) string {
	return resolveFrom(l.RepoRoot, p)
}

func resolveFrom(dir, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Clean(filepath.Join(dir, p))
}

// stripLineComments lets localaws.json carry `//` comment lines.
func stripLineComments(raw []byte) []byte {
	var out bytes.Buffer
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			out.WriteString("\n")
			continue
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	return out.Bytes()
}

// applyOverlays merges each overlay file (LOCALAWS_OVERLAY, a path list) onto
// localaws.json, in order, so a workspace that runs a repository's config can
// change it without editing the repository: objects merge key by key, null
// removes a key, and anything else (arrays included) replaces. Relative paths
// in an overlay still resolve against localaws.json's directory.
func applyOverlays(raw []byte, paths []string) ([]byte, error) {
	var base map[string]any
	if err := json.Unmarshal(raw, &base); err != nil {
		return nil, err
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		overlayRaw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("overlay: %w", err)
		}
		var overlay map[string]any
		if err := json.Unmarshal(stripLineComments(overlayRaw), &overlay); err != nil {
			return nil, fmt.Errorf("overlay %s: %w", path, err)
		}
		base = mergeJSON(base, overlay)
	}
	return json.Marshal(base)
}

func mergeJSON(base, overlay map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	for k, v := range overlay {
		switch v := v.(type) {
		case nil:
			delete(base, k)
		case map[string]any:
			prev, _ := base[k].(map[string]any)
			base[k] = mergeJSON(prev, v)
		default:
			base[k] = v
		}
	}
	return base
}

func decodeStrict(raw []byte, v any) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

// dotenvLine is the parser the `dotenv` npm package uses, so a value reaches
// a function exactly as it reaches the API (multi-line quoted values included).
var dotenvLine = regexp.MustCompile("(?m)^\\s*(?:export\\s+)?([\\w.-]+)(?:\\s*=\\s*?|:\\s+?)(\\s*'(?:\\\\'|[^'])*'|\\s*\"(?:\\\\\"|[^\"])*\"|\\s*`(?:\\\\`|[^`])*`|[^#\\r\\n]+)?\\s*(?:#.*)?$")

// ParseDotenv parses dotenv-format content.
func ParseDotenv(content string) map[string]string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	out := map[string]string{}
	for _, match := range dotenvLine.FindAllStringSubmatch(content, -1) {
		key := match[1]
		value := strings.TrimSpace(match[2])
		if len(value) >= 2 {
			first, last := value[0], value[len(value)-1]
			if (first == '"' || first == '\'' || first == '`') && first == last {
				value = value[1 : len(value)-1]
				if first == '"' {
					value = strings.ReplaceAll(value, "\\n", "\n")
					value = strings.ReplaceAll(value, "\\r", "\r")
				}
			}
		}
		out[key] = value
	}
	return out
}
