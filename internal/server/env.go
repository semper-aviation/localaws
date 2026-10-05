package server

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/googleauth"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/replay"
)

// Markers a manifest or config value can hold; expanded per function.
const (
	sqsURLMarker      = "localaws:sqs-url:"
	functionURLMarker = "localaws:function-url:"
	sendgridKeyMarker = "localaws:sendgrid-public-key"
)

// Markers for localaws's dummy Google service account, which its Google
// OAuth fake grants tokens to. The escaped key has literal \n for code
// that does .replace(/\\n/g, '\n') on a key from a one-line env file.
const (
	googleProjectMarker    = "localaws:google-project-id"
	googleEmailMarker      = "localaws:google-client-email"
	googleKeyMarker        = "localaws:google-private-key"
	googleEscapedKeyMarker = "localaws:google-private-key-escaped"
	googleAccountMarker    = "localaws:google-service-account"
)

// EnvVar is one variable localaws sets to point code at itself.
type EnvVar struct {
	Key   string
	Value string
}

// LoadEnvFiles reads the configured env files (missing ones are skipped).
func LoadEnvFiles(local *config.Local, verbose bool) map[string]string {
	env := map[string]string{}
	for _, file := range local.EnvFiles {
		raw, err := os.ReadFile(local.RepoPath(file))
		if err != nil {
			if verbose {
				logx.Printf("config", "env file %s not found, skipping", file)
			}
			continue
		}
		for k, v := range config.ParseDotenv(string(raw)) {
			env[k] = v
		}
		if verbose {
			logx.Printf("config", "loaded %s", file)
		}
	}
	return env
}

// UpstreamsFile is where replay upstreams are remembered.
func UpstreamsFile(local *config.Local) string {
	return filepath.Join(local.DataDir, "state", "replay-upstreams.json")
}

// ReplayServices resolves each configured replay variable's real upstream:
// localaws.json, else the env files (unless they already point here), else
// what was remembered from an earlier run.
func ReplayServices(local *config.Local, fileEnv map[string]string, upstreams *replay.Upstreams) []replay.Service {
	names := make([]string, 0, len(local.Replay))
	for name := range local.Replay {
		names = append(names, name)
	}
	sort.Strings(names)
	var out []replay.Service
	for _, name := range names {
		cfg := local.Replay[name]
		upstream := cfg.Upstream
		if upstream == "" {
			if v := fileEnv[name]; v != "" && !replay.IsLocal(v) {
				upstream = v
			} else {
				upstream = upstreams.Get(name)
			}
		}
		if upstream == "" {
			continue
		}
		upstreams.Remember(name, upstream)
		matchBody := true
		if cfg.MatchBody != nil {
			matchBody = *cfg.MatchBody
		}
		out = append(out, replay.Service{Var: name, Upstream: upstream, Mode: cfg.Mode, MatchBody: matchBody, SigV4: cfg.SigV4})
	}
	return out
}

// ServiceEnv is every variable that points the code at localaws: AWS
// endpoints, the service fakes' base URLs (serviceUrlEnv), queue URLs,
// catch-all hooks and recorded partner APIs. forFunctions adds what only
// functions use.
func ServiceEnv(local *config.Local, services []replay.Service, forFunctions bool) []EnvVar {
	base := local.BaseURL()
	vars := []EnvVar{
		{"AWS_ENDPOINT_URL_SQS", base},
		{"AWS_ENDPOINT_URL_S3", base},
		{"AWS_ENDPOINT_URL_LAMBDA", base},
		{"AWS_ENDPOINT_URL_KMS", base},
	}
	if forFunctions {
		vars = append(vars, EnvVar{"AWS_ENDPOINT_URL_SECRETS_MANAGER", base})
	}
	vars = append(vars, sortedEnv(local.ServiceURLEnv, func(fake string) string { return base + config.ServiceFakes[fake].URLPath() })...)
	vars = append(vars, sortedEnv(local.HookURLEnv, func(name string) string { return base + "/_hooks/" + name })...)
	vars = append(vars, sortedEnv(local.QueueURLEnv, local.QueueURL)...)
	for _, svc := range services {
		// A service reached by its hosts is not an env var.
		if len(local.Replay[svc.Var].Hosts) > 0 {
			continue
		}
		vars = append(vars, EnvVar{svc.Var, replay.URL(base, svc.Var, svc.Upstream)})
	}
	return vars
}

// InterceptConfig is what the preload routes by, before its env and
// process are set. Without an intercept section it routes nothing and only
// keeps localaws's variables over dotenv's.
func InterceptConfig(local *config.Local) intercept.Config {
	cfg := intercept.Config{Base: local.BaseURL(), Unknown: intercept.Allow}
	i := local.Intercept
	if i == nil {
		return cfg
	}
	cfg.Route = true
	cfg.Unknown = i.Unknown
	cfg.AWS = i.RoutesAWS()
	cfg.Rewrite = i.RewriteResponses
	for _, key := range sortedKeys(i.Hosts) {
		// Load validated every target.
		if rule, err := intercept.ParseTarget(key, i.Hosts[key], intercept.Targets{Fakes: config.FakeMounts()}); err == nil {
			cfg.Rules = append(cfg.Rules, rule)
		}
	}
	for _, name := range sortedKeys(local.Replay) {
		for _, key := range local.Replay[name].Hosts {
			host, path, _ := intercept.SplitPattern(key)
			rule := intercept.ReplayRule(host, name)
			rule.Path = path
			cfg.Rules = append(cfg.Rules, rule)
		}
	}
	return cfg
}

// credentialVars are what a dummy-credentials environment drops, so the SDK
// uses the dummy keys rather than a profile or a role.
var credentialVars = []string{"AWS_PROFILE", "AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN"}

func dropCredentials(env map[string]string) {
	for k := range env {
		if strings.HasPrefix(k, "AWS_CONTAINER_") || slices.Contains(credentialVars, k) {
			delete(env, k)
		}
	}
	env["AWS_ACCESS_KEY_ID"] = "localaws"
	env["AWS_SECRET_ACCESS_KEY"] = "localaws"
}

// authoritative is the preload's env: the given keys at their values in
// env, and the credential variables unset when credentials are dummy.
func authoritative(env map[string]string, keys []string, dummy bool) map[string]*string {
	out := map[string]*string{}
	for _, k := range keys {
		if v, ok := env[k]; ok {
			out[k] = &v
		}
	}
	if dummy {
		for _, k := range credentialVars {
			out[k] = nil
		}
	}
	return out
}

// MissingDefaults are the envDefaults the env files leave unset: keys the
// fakes never check but the code refuses to run without.
func MissingDefaults(local *config.Local, fileEnv map[string]string) []EnvVar {
	var out []EnvVar
	for _, v := range sortedEnv(local.EnvDefaults, func(v string) string { return v }) {
		if fileEnv[v.Key] == "" && !strings.HasPrefix(v.Value, "localaws:") {
			out = append(out, v)
		}
	}
	return out
}

func sortedEnv(m map[string]string, value func(string) string) []EnvVar {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]EnvVar, 0, len(keys))
	for _, k := range keys {
		out = append(out, EnvVar{k, value(m[k])})
	}
	return out
}

// functionEnv layers, lowest first: the shell, the env files, Lambda's
// defaults, the stack's own variables, localaws's service URLs,
// localaws.json, then what localaws must control (region, AWS endpoints,
// credentials).
func (s *Server) functionEnv(name string, stackEnv map[string]string) []string {
	local := s.Local
	env := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	for k, v := range s.FileEnv {
		env[k] = v
	}
	// Lambda's default. TZ isn't reserved, so a stack or localaws.json may
	// set its own; the shell's and the env files' don't reach the function.
	// https://docs.aws.amazon.com/lambda/latest/dg/configuration-envvars.html
	env["TZ"] = ":UTC"
	for k, v := range stackEnv {
		env[k] = s.expand(v)
	}
	for k, v := range local.EnvDefaults {
		if env[k] == "" {
			env[k] = s.expand(v)
		}
	}
	for _, v := range ServiceEnv(local, s.replayServices, true) {
		env[v.Key] = v.Value
	}
	applyEnv(env, local.FunctionEnv, s.expand)
	applyEnv(env, local.FunctionOverrides[name].Env, s.expand)
	env["AWS_REGION"] = local.Region
	env["AWS_DEFAULT_REGION"] = local.Region
	for _, key := range []string{"AWS_ENDPOINT_URL_SQS", "AWS_ENDPOINT_URL_S3", "AWS_ENDPOINT_URL_LAMBDA", "AWS_ENDPOINT_URL_KMS", "AWS_ENDPOINT_URL_SECRETS_MANAGER"} {
		env[key] = local.BaseURL()
	}
	credentials := local.AWSCredentials
	if o := local.FunctionOverrides[name].AWSCredentials; o != "" {
		credentials = o
	}
	if credentials != "inherit" {
		dropCredentials(env)
	}
	if local.Intercept != nil {
		// What localaws set stays set if the code loads an env file itself.
		keys := []string{"AWS_REGION", "AWS_DEFAULT_REGION", "AWS_ENDPOINT_URL_SECRETS_MANAGER"}
		for _, v := range ServiceEnv(local, s.replayServices, true) {
			keys = append(keys, v.Key)
		}
		keys = append(keys, slices.Collect(maps.Keys(local.FunctionEnv))...)
		keys = append(keys, slices.Collect(maps.Keys(local.FunctionOverrides[name].Env))...)
		if credentials != "inherit" {
			keys = append(keys, "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY")
		}
		cfg := InterceptConfig(local)
		cfg.Env = authoritative(env, keys, credentials != "inherit")
		env[intercept.EnvVar] = cfg.Encode()
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// expand replaces the localaws markers a value may hold.
func (s *Server) expand(v string) string {
	switch {
	case strings.HasPrefix(v, sqsURLMarker):
		return s.Local.QueueURL(strings.TrimPrefix(v, sqsURLMarker))
	case strings.HasPrefix(v, functionURLMarker):
		return s.FunctionURL(strings.TrimPrefix(v, functionURLMarker))
	case v == sendgridKeyMarker:
		return s.Webhooks.SendGridPublicKey()
	case v == googleProjectMarker:
		return googleauth.ProjectID
	case v == googleEmailMarker:
		return googleauth.ClientEmail
	case v == googleKeyMarker:
		return s.Google.PrivateKeyPEM()
	case v == googleEscapedKeyMarker:
		return strings.ReplaceAll(s.Google.PrivateKeyPEM(), "\n", `\n`)
	case v == googleAccountMarker:
		return s.Google.JSON()
	}
	return v
}

// applyEnv sets each variable; a JSON null unsets it, as Lambda leaves
// APP_ENV and friends unset where the API's env file sets them.
func applyEnv(env map[string]string, values map[string]*string, expand func(string) string) {
	for k, v := range values {
		if v == nil {
			delete(env, k)
			continue
		}
		env[k] = expand(*v)
	}
}
