// Package config loads localaws.json (the project's settings) and the
// manifest that describes its functions (see MANIFEST.md).
package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/replay"
)

// ManifestSchemaVersion is the manifest format this localaws reads.
const ManifestSchemaVersion = 1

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

// Local is localaws.json. Relative paths resolve against the file's directory
// (manifest, repoRoot, dataDir) or the repository root (envFiles, watch).
type Local struct {
	Port                        int                         `json:"port"`
	Manifest                    string                      `json:"manifest"`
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
	Replay                      map[string]ReplayService    `json:"replay"`
	Path                        string                      `json:"-"`
}

// WebhookTarget is the function that receives a provider's webhooks and
// the variables in its environment that hold what signing needs.
type WebhookTarget struct {
	Function         string `json:"function"`
	SecretEnv        string `json:"secretEnv"`
	URLEnv           string `json:"urlEnv"`
	AuthorizationEnv string `json:"authorizationEnv"`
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

// ServiceFakes maps a fake's name to its path on the server, for
// serviceUrlEnv.
var ServiceFakes = map[string]string{
	"sendgrid": "",
	"stripe":   "",
	"slack":    "/_slack/api/",
	"twilio":   "/_twilio",
	"hubspot":  "/_hubspot",
	"push":     "/_push",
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
}

// HubSpotAssociationType is the unlabelled association type between two
// object types, keyed "<fromType>/<toType>", and its id from the other side.
type HubSpotAssociationType struct {
	DefaultTypeID        int `json:"defaultTypeId"`
	InverseDefaultTypeID int `json:"inverseDefaultTypeId"`
}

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

// ReplayService configures one recorded partner API (keyed by env var).
type ReplayService struct {
	Upstream  string `json:"upstream"`
	Mode      string `json:"mode"`
	MatchBody *bool  `json:"matchBody"`
	// SigV4 names the AWS service to sign for (e.g. "bedrock").
	SigV4 string `json:"sigv4"`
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
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return nil, nil, err
	}
	local := &Local{}
	if err := decodeStrict(stripLineComments(raw), local); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", abs, err)
	}
	local.Path = abs
	local.applyDefaults()
	dir := filepath.Dir(abs)
	local.Manifest = resolveFrom(dir, local.Manifest)
	local.RepoRoot = resolveFrom(dir, local.RepoRoot)
	local.DataDir = resolveFrom(dir, local.DataDir)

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
	for pair, t := range local.HubSpot.AssociationTypes {
		if from, to, ok := strings.Cut(pair, "/"); !ok || from == "" || to == "" || t.DefaultTypeID <= 0 {
			return nil, nil, fmt.Errorf("%s: hubspot.associationTypes.%s needs a \"<fromType>/<toType>\" key and a defaultTypeId", abs, pair)
		}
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
	manifestRaw, err := os.ReadFile(local.Manifest)
	if err != nil {
		hint := ""
		if local.ManifestCommand != "" {
			hint = " (generate it with `" + local.ManifestCommand + "`)"
		}
		return nil, nil, fmt.Errorf("reading manifest%s: %w", hint, err)
	}
	manifest := &Manifest{}
	if err := json.Unmarshal(manifestRaw, manifest); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", local.Manifest, err)
	}
	if manifest.SchemaVersion != ManifestSchemaVersion {
		return nil, nil, fmt.Errorf("%s has manifest schema %d; this localaws reads schema %d — update localaws or regenerate the manifest", local.Manifest, manifest.SchemaVersion, ManifestSchemaVersion)
	}
	manifest.Queues = append(manifest.Queues, local.ExtraQueues...)
	manifest.Buckets = append(manifest.Buckets, local.ExtraBuckets...)
	return local, manifest, nil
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

func (l *Local) applyDefaults() {
	if l.Port == 0 {
		l.Port = 4566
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

// BaseURL is what SDK clients and the CLI use to reach the server.
func (l *Local) BaseURL() string {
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
