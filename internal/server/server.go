// Package server wires the emulators to one HTTP listener.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/semper-aviation/localaws/internal/fragment"
	"github.com/semper-aviation/localaws/internal/frankfurter"
	"github.com/semper-aviation/localaws/internal/increase"
	"github.com/semper-aviation/localaws/internal/traces"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semper-aviation/localaws/internal/checkout"
	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/dineup"
	"github.com/semper-aviation/localaws/internal/esm"
	"github.com/semper-aviation/localaws/internal/events"
	"github.com/semper-aviation/localaws/internal/googleauth"
	"github.com/semper-aviation/localaws/internal/guard"
	"github.com/semper-aviation/localaws/internal/hooks"
	"github.com/semper-aviation/localaws/internal/hubspot"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/kms"
	"github.com/semper-aviation/localaws/internal/lambda"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/nylas"
	"github.com/semper-aviation/localaws/internal/opensearch"
	"github.com/semper-aviation/localaws/internal/outbox"
	"github.com/semper-aviation/localaws/internal/pgbridge"
	"github.com/semper-aviation/localaws/internal/push"
	"github.com/semper-aviation/localaws/internal/replay"
	"github.com/semper-aviation/localaws/internal/s3"
	"github.com/semper-aviation/localaws/internal/scenarios"
	"github.com/semper-aviation/localaws/internal/schedule"
	"github.com/semper-aviation/localaws/internal/secrets"
	"github.com/semper-aviation/localaws/internal/sendgrid"
	"github.com/semper-aviation/localaws/internal/slack"
	"github.com/semper-aviation/localaws/internal/sqs"
	"github.com/semper-aviation/localaws/internal/stacksync"
	"github.com/semper-aviation/localaws/internal/state"
	"github.com/semper-aviation/localaws/internal/stripe"
	"github.com/semper-aviation/localaws/internal/twilio"
	"github.com/semper-aviation/localaws/internal/webhooks"
)

// Options are command-line overrides.
type Options struct {
	Schedules  *bool
	NoPostgres bool
}

// Server is a running localaws.
type Server struct {
	Local    *config.Local
	Manifest *config.Manifest
	FileEnv  map[string]string

	State      *state.Manager
	SQS        *sqs.Engine
	Lambda     *lambda.Manager
	Bus        *events.Bus
	S3         *s3.Store
	Outbox     *outbox.Store
	HubSpot    *hubspot.API
	Stripe     *stripe.API
	Hooks      *hooks.API
	Replay     *replay.Proxy
	Webhooks   *webhooks.Sender
	Nylas      *nylas.Store
	Fragment   *fragment.API
	Increase   *increase.API
	Checkout   *checkout.API
	DineUp     *dineup.API
	Traces     *traces.API
	OpenSearch *opensearch.API
	// Google is the dummy service account the google markers expand to.
	Google   *googleauth.ServiceAccount
	Postgres string // redacted URL, empty when the bridge is off
	// Sync keeps HubSpot and the hs_* tables in step; nil when it is off,
	// for the reason in syncOff.
	Sync *stacksync.Syncer
	// Scenarios runs localaws.json's scenarios; their SQL uses the bridge's
	// database.
	Scenarios *scenarios.Runner

	replayServices     []replay.Service
	poller             *esm.Poller
	mappings           []esm.Mapping
	bridge             *pgbridge.Bridge
	syncState          *stacksync.State
	syncOff            string
	lambdaAPI          *lambda.API
	sqsAPI             *sqs.API
	s3API              *s3.API
	secretsAPI         *secrets.API
	kmsAPI             *kms.API
	mail               *sendgrid.Catcher
	slackAPI           *slack.API
	twilioAPI          *twilio.API
	pushAPI            *push.API
	googleOAuth        *googleauth.TokenAPI
	eventBridgeBuckets map[string]bool
	eventsAPI          *events.API
	fxRates            *frankfurter.API
	egress             egressLog
}

// New builds every emulator from the config and manifest.
func New(local *config.Local, manifest *config.Manifest, opts Options) (*Server, error) {
	if unknown := guard.Unknown(local.Guard.Allow); len(unknown) > 0 {
		return nil, fmt.Errorf("guard.allow in localaws.json names unknown rule(s) %s; the rules are %s", strings.Join(unknown, ", "), strings.Join(guard.RuleIDs(), ", "))
	}
	s := &Server{Local: local, Manifest: manifest, FileEnv: LoadEnvFiles(local, true)}
	var err error
	if s.State, err = state.New(filepath.Join(local.DataDir, "state")); err != nil {
		return nil, err
	}

	s.SQS = sqs.NewEngine(local.AccountID, local.Region, local.QueueURL)
	for _, q := range manifest.Queues {
		s.SQS.Create(sqs.QueueConfig{
			Name:                      q.Name,
			Fifo:                      q.Fifo,
			VisibilityTimeout:         time.Duration(q.VisibilityTimeoutSeconds) * time.Second,
			ContentBasedDeduplication: q.ContentBasedDeduplication,
			DeadLetterQueue:           q.DeadLetterQueue,
			MaxReceiveCount:           q.MaxReceiveCount,
		})
	}
	for _, name := range local.QueueURLEnv {
		s.SQS.Create(sqs.QueueConfig{Name: name})
	}

	s.Outbox = outbox.New(500)
	if err := hubspot.CheckTypes(hubspotConfig(local)); err != nil {
		return nil, err
	}
	s.HubSpot = hubspot.New(hubspotConfig(local))
	s.Stripe = stripe.New()
	hookResponses := map[string]hooks.Response{}
	for name, h := range local.Hooks {
		hookResponses[name] = hooks.Response{Status: h.Status, Body: h.Body}
	}
	s.Hooks = hooks.New(s.Outbox, hookResponses)
	if s.Replay, err = replay.New(filepath.Join(local.DataDir, "replay")); err != nil {
		return nil, err
	}
	s.Replay.Region = local.Region
	s.replayServices = ReplayServices(local, s.FileEnv, replay.LoadUpstreams(UpstreamsFile(local)))
	for _, svc := range s.replayServices {
		s.Replay.Add(svc)
	}
	// Before any function's environment is built: the markers need it.
	if s.Google, err = googleauth.LoadServiceAccount(local.DataDir); err != nil {
		return nil, err
	}
	s.googleOAuth = &googleauth.TokenAPI{Account: s.Google}

	delays := make([]time.Duration, 0, len(local.AsyncRetryDelaysSeconds))
	for _, d := range local.AsyncRetryDelaysSeconds {
		delays = append(delays, time.Duration(d)*time.Second)
	}
	nodeArgs := local.NodeArgs
	if local.Intercept != nil {
		// Next to bootstrap.cjs; every function process requires it first.
		preload, err := intercept.Write(filepath.Join(local.DataDir, "runtime"))
		if err != nil {
			return nil, err
		}
		nodeArgs = append(slices.Clone(local.NodeArgs), "--require", preload)
	}
	manager, err := lambda.NewManager(lambda.Options{
		Node:             local.Node,
		NodeArgs:         nodeArgs,
		DataDir:          local.DataDir,
		Region:           local.Region,
		Account:          local.AccountID,
		Environment:      manifest.Environment,
		AsyncRetryDelays: delays,
		BuildCommand:     local.BuildCommand,
		NoFreeze:         local.FreezeIdleFunctions != nil && !*local.FreezeIdleFunctions,
		IdleTimeout:      idleTimeout(local.IdleEnvironmentMinutes),
	})
	if err != nil {
		return nil, err
	}
	s.Lambda = manager
	if s.Webhooks, err = webhooks.New(local.DataDir, local.BaseURL(), manager, s.Outbox, s.Stripe, local.Webhooks); err != nil {
		return nil, err
	}
	if s.Nylas, err = newNylas(local); err != nil {
		return nil, err
	}
	s.Webhooks.Nylas = s.Nylas
	s.Webhooks.NylasApps = local.Nylas.Applications
	s.Webhooks.AppEnv = s.appEnv
	s.Webhooks.LocalHosts = local.LocalHosts
	if s.Fragment, err = fragment.New(local.Fragment, filepath.Dir(local.Path)); err != nil {
		return nil, err
	}
	s.Increase = increase.New(s.increaseSeed())
	s.Checkout = checkout.New()
	s.DineUp = dineup.New()
	s.Webhooks.DineUp = s.DineUp
	s.Traces = traces.New(local.Traces)
	s.OpenSearch = opensearch.New()
	s.fxRates = frankfurter.New()

	if local.FunctionOverrides, err = resolveOverrides(local.FunctionOverrides, manifest); err != nil {
		return nil, err
	}
	var violations []string
	seen := map[string]bool{}
	// Functions see a replay variable as the local proxy, which forwards to
	// the upstream with their credentials, so the upstream is what counts.
	upstreams := map[string]string{}
	for _, svc := range s.replayServices {
		upstreams[svc.Var] = svc.Upstream
	}
	for _, v := range guard.Check(upstreams, local.Postgres.AllowedHosts, local.Guard.Allow) {
		violations = append(violations, fmt.Sprintf("%s: %s, as its replay upstream (set in localaws.json replay, the env files, or %s) (%s)", v.Variable, v.Reason, UpstreamsFile(local), v.Rule))
	}
	for _, fn := range manifest.Functions {
		concurrency := local.FunctionConcurrency
		if fn.ReservedConcurrency != nil && *fn.ReservedConcurrency < concurrency {
			concurrency = *fn.ReservedConcurrency
		}
		env := s.functionEnv(fn.Name, fn.Environment)
		for _, v := range guard.Check(guard.EnvMap(env), local.Postgres.AllowedHosts, local.Guard.Allow) {
			if !seen[v.String()] {
				seen[v.String()] = true
				violations = append(violations, v.String())
			}
		}
		manager.Register(lambda.Spec{
			Name:        fn.Name,
			Stack:       fn.Stack,
			Handler:     fn.Handler,
			TaskRoot:    local.RepoRoot,
			Timeout:     time.Duration(fn.TimeoutSeconds) * time.Second,
			MemoryMB:    fn.MemoryMB,
			Concurrency: max(concurrency, 1),
			Env:         env,
			FunctionURL: fn.FunctionURL,
			Disabled:    local.FunctionOverrides[fn.Name].Disabled || (fn.ReservedConcurrency != nil && *fn.ReservedConcurrency == 0),
		})
	}
	if len(violations) > 0 {
		return nil, fmt.Errorf("%w:\n  %s\nFix the env files, or waive a rule by id in localaws.json guard.allow if you mean it", ErrProduction, strings.Join(violations, "\n  "))
	}

	s.Bus = &events.Bus{Engine: s.SQS, Lambda: manager, Region: local.Region, Account: local.AccountID}
	schedulesOn := local.Schedules.Enabled
	if opts.Schedules != nil {
		schedulesOn = *opts.Schedules
	}
	for _, rule := range manifest.Rules {
		r, err := buildRule(rule, schedulesOn, local.Schedules.Only, manager)
		if err != nil {
			return nil, err
		}
		s.Bus.Add(r)
	}

	if s.S3, err = s3.NewStore(filepath.Join(local.DataDir, "s3")); err != nil {
		return nil, err
	}
	s.eventBridgeBuckets = map[string]bool{}
	for _, b := range manifest.Buckets {
		if err := s.S3.CreateBucket(b.Name); err != nil {
			return nil, err
		}
		if b.EventBridge {
			s.eventBridgeBuckets[b.Name] = true
		}
	}
	if s.kmsAPI, err = kms.New(filepath.Join(local.DataDir, "kms"), local.Region, local.AccountID); err != nil {
		return nil, err
	}

	// State restored before anything can change it.
	s.State.Register("sqs", s.SQS)
	s.State.Register("outbox", s.Outbox)
	s.State.Register("invocations", s.Lambda.History)
	s.State.Register("hubspot", s.HubSpot)
	s.State.Register("stripe", s.Stripe)
	s.State.Register("hooks", s.Hooks)
	s.State.Register("replay", s.Replay)
	s.syncState = stacksync.NewState()
	s.State.Register("stacksync", s.syncState)
	s.State.Register("nylas", s.Nylas)
	s.State.Register("persona", s.Webhooks.Persona)
	s.State.Register("plaid", s.Webhooks.Plaid)
	s.State.Register("fragment", s.Fragment)
	s.State.Register("increase", s.Increase)
	s.State.Register("checkout", s.Checkout)
	s.State.Register("dineup", s.DineUp)
	s.State.Register("traces", s.Traces)
	s.State.Register("opensearch", s.OpenSearch)
	s.SQS.OnChange = s.State.Notifier("sqs")
	s.Outbox.OnChange = s.State.Notifier("outbox")
	s.Lambda.History.OnChange = s.State.Notifier("invocations")
	s.HubSpot.OnChange = s.State.Notifier("hubspot")
	s.Stripe.OnChange = s.State.Notifier("stripe")
	s.Hooks.OnChange = s.State.Notifier("hooks")
	s.Replay.OnChange = s.State.Notifier("replay")
	s.syncState.OnChange = s.State.Notifier("stacksync")
	s.Nylas.OnChange = s.State.Notifier("nylas")
	s.Nylas.OnUpdate = s.nylasUpdated
	s.Nylas.OnSent = s.nylasSent
	s.Nylas.OnReplied = s.nylasReplied
	s.Webhooks.Persona.OnChange = s.State.Notifier("persona")
	s.Webhooks.Plaid.OnChange = s.State.Notifier("plaid")
	s.Fragment.OnChange = s.State.Notifier("fragment")
	s.Increase.OnChange = s.State.Notifier("increase")
	s.Checkout.OnChange = s.State.Notifier("checkout")
	s.DineUp.OnChange = s.State.Notifier("dineup")
	s.Traces.OnChange = s.State.Notifier("traces")
	s.OpenSearch.OnChange = s.State.Notifier("opensearch")

	s.mail = &sendgrid.Catcher{Outbox: s.Outbox}
	channels := make([]slack.Channel, 0, len(local.Slack.Channels))
	for _, c := range local.Slack.Channels {
		channels = append(channels, slack.Channel{ID: c.ID, Name: c.Name, NotMember: c.Member != nil && !*c.Member, Archived: c.Archived})
	}
	s.slackAPI = slack.New(s.Outbox, channels, local.Slack.Strict)
	s.twilioAPI = &twilio.API{Outbox: s.Outbox}
	if local.Twilio.AutoStatusCallbacks {
		s.twilioAPI.AfterSend = s.reportSMSDelivery
	}
	s.pushAPI = &push.API{Outbox: s.Outbox}
	if local.Stripe.AutoWebhooks {
		s.Stripe.OnEvent = func(e stripe.Event) {
			res, err := s.Webhooks.StripeEvent(context.Background(), e)
			if err != nil {
				logx.Warnf("stripe", "sending %s: %v", e.Type, err)
				return
			}
			logx.Printf("stripe", "sent %s to %s → %d", e.Type, res.Function, res.Status)
		}
	}
	s.lambdaAPI = &lambda.API{Manager: manager}
	s.sqsAPI = &sqs.API{Engine: s.SQS}
	s.secretsAPI = &secrets.API{Region: local.Region, Account: local.AccountID, Values: local.SecretValues()}
	s.s3API = &s3.API{Store: s.S3, Region: local.Region, Account: local.AccountID, EventBridge: s.eventBridgeBuckets, Notify: s.Bus.Put,
		Fallback: s.s3Fallbacks(), OnFallback: s.noteFallback}
	s.eventsAPI = &events.API{Bus: s.Bus, Region: local.Region, Account: local.AccountID}

	var failureVisibility *time.Duration
	if local.SQSFailureVisibilitySeconds != nil {
		d := time.Duration(*local.SQSFailureVisibilitySeconds) * time.Second
		failureVisibility = &d
	}
	s.poller = &esm.Poller{Engine: s.SQS, Lambda: manager, Region: local.Region, Account: local.AccountID}
	for _, m := range manifest.EventSourceMappings {
		spec, ok := manager.Spec(m.Function)
		if !ok || spec.Disabled {
			continue
		}
		s.mappings = append(s.mappings, esm.Mapping{
			Queue:                   m.Queue,
			Function:                m.Function,
			BatchSize:               m.BatchSize,
			BatchingWindow:          time.Duration(m.MaxBatchingWindowSeconds) * time.Second,
			ReportBatchItemFailures: m.ReportBatchItemFailures,
			Pollers:                 spec.Concurrency,
			FailureVisibility:       failureVisibility,
		})
	}

	pgURL := ""
	if (local.Postgres.Enabled == nil || *local.Postgres.Enabled) && !opts.NoPostgres {
		url := local.Postgres.URL
		if url == "" {
			url, err = pgbridge.URLFromEnv(s.FileEnv)
			if err != nil {
				logx.Warnf("postgres", "bridge off: %v (set postgres.url in localaws.json, or pass --no-postgres)", err)
			}
		}
		if url != "" {
			if err := pgbridge.CheckLocal(url, local.Postgres.AllowedHosts); err != nil {
				return nil, err
			}
			s.bridge = &pgbridge.Bridge{
				URL:           url,
				Settings:      PostgresSettings(local, manifest),
				PendingMaxAge: time.Duration(local.Postgres.PendingMaxAgeMinutes) * time.Minute,
				Lambda:        manager,
			}
			s.Postgres = pgbridge.Redacted(url)
			pgURL = url
		}
	}
	switch sync := local.HubSpot.Sync; {
	case sync == nil:
		s.syncOff = "localaws.json has no hubspot.sync section"
	case sync.Enabled != nil && !*sync.Enabled:
		s.syncOff = "hubspot.sync.enabled is false"
	case pgURL == "":
		s.syncOff = "the postgres bridge is off, and the sync uses its database"
	default:
		s.Sync = stacksync.New(SyncConfig(local, pgURL), s.HubSpot, s.syncState)
	}
	s.Scenarios = s.newScenarios(opts)
	return s, nil
}

// SyncConfig is the HubSpot sync's config, its tables in name order.
// idleTimeout turns idleEnvironmentMinutes into the manager's IdleTimeout; 0 or
// less keeps warm environments.
func idleTimeout(minutes *float64) time.Duration {
	if minutes == nil || *minutes <= 0 {
		return 0
	}
	return time.Duration(*minutes * float64(time.Minute))
}

func SyncConfig(local *config.Local, url string) stacksync.Config {
	sync := local.HubSpot.Sync
	cfg := stacksync.Config{URL: url, ChangeLog: sync.ChangeLog, PollInterval: time.Duration(sync.PollIntervalMs) * time.Millisecond}
	if sync.Tables != "" {
		cfg.Discover = &stacksync.Discovery{Prefix: sync.Tables, Types: sync.Types, Properties: sync.Properties, Skip: sync.Skip}
	}
	for _, name := range sortedKeys(sync.Objects) {
		o := sync.Objects[name]
		cfg.Objects = append(cfg.Objects, stacksync.ObjectTable{Table: name, Type: o.Type, Properties: o.Properties, Skip: o.Skip, Direction: stacksync.Direction(o.Direction)})
	}
	for _, name := range sortedKeys(sync.Associations) {
		a := sync.Associations[name]
		cfg.Associations = append(cfg.Associations, stacksync.AssociationTable{
			Table: name, From: a.From, To: a.To, FromColumn: a.FromColumn, ToColumn: a.ToColumn,
			TypeColumn: a.TypeColumn, LabelColumn: a.LabelColumn, Direction: stacksync.Direction(a.Direction),
		})
	}
	return cfg
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ErrProduction is why New refuses a function environment that points at
// production.
var ErrProduction = errors.New("refusing to run functions against production")

// resolveOverrides keys functionOverrides by the deployed function name,
// accepting a name without the environment suffix as other references do.
// A key that names no function is an error rather than silently ignored.
func resolveOverrides(overrides map[string]config.FunctionOverride, manifest *config.Manifest) (map[string]config.FunctionOverride, error) {
	names := map[string]bool{}
	for _, fn := range manifest.Functions {
		names[fn.Name] = true
	}
	out := make(map[string]config.FunctionOverride, len(overrides))
	from := map[string]string{}
	for key, o := range overrides {
		name := key
		if !names[name] {
			name = key + "-" + manifest.Environment
		}
		if !names[name] {
			return nil, fmt.Errorf("functionOverrides.%s names no function in the manifest", key)
		}
		if other, dup := from[name]; dup {
			return nil, fmt.Errorf("functionOverrides.%s and functionOverrides.%s are the same function", other, key)
		}
		from[name] = key
		out[name] = o
	}
	return out, nil
}

// PostgresSettings are what the trigger shim checks invocations against.
func PostgresSettings(local *config.Local, manifest *config.Manifest) pgbridge.Settings {
	names := make([]string, 0, len(manifest.Functions))
	for _, fn := range manifest.Functions {
		names = append(names, fn.Name)
	}
	return pgbridge.Settings{
		AllowedHosts:      local.Postgres.AllowedHosts,
		Functions:         names,
		ExternalFunctions: local.Postgres.ExternalFunctions,
		Environment:       manifest.Environment,
		Immediate:         local.Postgres.Immediate,
	}
}

// reportSMSDelivery sends the status callbacks Twilio would.
func (s *Server) reportSMSDelivery(item outbox.Item) {
	for _, status := range twilio.DeliveryCallbacks(item) {
		time.Sleep(time.Second)
		res, err := s.Webhooks.Send(context.Background(), webhooks.Request{Provider: "twilio", Event: status, Ref: item.Meta["sid"]})
		if err != nil {
			logx.Warnf("twilio", "status callback %s: %v", status, err)
			return
		}
		logx.Printf("twilio", "status callback %s for %s → %d", status, item.Meta["sid"], res.Status)
	}
}

func hubspotConfig(local *config.Local) hubspot.Config {
	out := hubspot.Config{
		Strict:            local.HubSpot.Strict,
		Properties:        map[string]hubspot.Property{},
		AssociationTypes:  map[string]hubspot.PairTypes{},
		AssociationLabels: local.HubSpot.AssociationLabels,
	}
	for key, p := range local.HubSpot.Properties {
		options := make([]hubspot.Option, 0, len(p.Options))
		for _, o := range p.Options {
			options = append(options, hubspot.Option{Value: o.Value, Label: o.Label})
		}
		out.Properties[key] = hubspot.Property{Label: p.Label, Type: p.Type, FieldType: p.FieldType, Options: options}
	}
	for key, t := range local.HubSpot.AssociationTypes {
		pt := hubspot.PairTypes{DefaultTypeID: t.DefaultTypeID, InverseDefaultTypeID: t.InverseDefaultTypeID}
		for _, l := range t.Labels {
			pt.Labels = append(pt.Labels, hubspot.LabelType{TypeID: l.TypeID, InverseTypeID: l.InverseTypeID, Label: l.Label, InverseLabel: l.InverseLabel})
		}
		out.AssociationTypes[key] = pt
	}
	return out
}

// buildRule turns a manifest rule into a bus rule. Enabled follows the
// schedules setting for a rule with a schedule, even one that also has an
// event pattern: the pattern routes either way.
func buildRule(rule config.Rule, schedulesOn bool, only []string, manager *lambda.Manager) (*events.Rule, error) {
	r := &events.Rule{Name: rule.Name}
	for _, t := range rule.Targets {
		r.Targets = append(r.Targets, events.Target{Function: t.Function, Queue: t.Queue, Input: t.Input})
	}
	if len(rule.EventPattern) > 0 && string(rule.EventPattern) != "null" {
		if err := json.Unmarshal(rule.EventPattern, &r.Pattern); err != nil {
			return nil, fmt.Errorf("rule %s pattern: %w", rule.Name, err)
		}
	}
	if rule.Schedule == "" {
		r.Enabled = true
		return r, nil
	}
	expr, err := schedule.Parse(rule.Schedule)
	if err != nil {
		return nil, fmt.Errorf("rule %s: %w", rule.Name, err)
	}
	r.Schedule = expr
	r.Enabled = schedulesOn && (len(only) == 0 || targetsAny(r, only, manager))
	return r, nil
}

func targetsAny(r *events.Rule, only []string, m *lambda.Manager) bool {
	for _, t := range r.Targets {
		for _, name := range only {
			if resolved, ok := m.Resolve(name); ok && resolved == t.Function {
				return true
			}
		}
	}
	return false
}

// Run serves until ctx is done.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", net.JoinHostPort(s.Local.Listen, strconv.Itoa(s.Local.Port)))
	if err != nil {
		return fmt.Errorf("listening on %d (is localaws already running?): %w", s.Local.Port, err)
	}
	srv := newHTTPServer(s)
	s.poller.Start(ctx, s.mappings)
	s.Bus.RunSchedules(ctx)
	// The bridge stops before the Lambda manager: it marks what is still
	// running, and must not queue invocations on a manager that has shut down.
	bridgeCtx, stopBridge := context.WithCancel(ctx)
	defer stopBridge()
	bridgeDone := make(chan struct{})
	if s.bridge != nil {
		go func() {
			defer close(bridgeDone)
			s.bridge.Run(bridgeCtx)
		}()
	} else {
		close(bridgeDone)
	}
	syncCtx, stopSync := context.WithCancel(ctx)
	defer stopSync()
	syncDone := make(chan struct{})
	if s.Sync != nil {
		go func() {
			defer close(syncDone)
			s.Sync.Run(syncCtx)
		}()
	} else {
		close(syncDone)
	}
	go s.watchCode(ctx)
	s.banner()

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		logx.Printf("localaws", "shutting down")
	case err = <-errc:
	}
	stopBridge()
	<-bridgeDone
	// Before the state closes, so its last write has the sync's queue.
	stopSync()
	<-syncDone
	s.Lambda.Shutdown()
	shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	s.State.Close()
	return err
}

// newHTTPServer serves HTTP/1.1 and, on the same port, HTTP/2 without TLS
// (prior knowledge, as firebase-admin's FCM client speaks it once the
// intercept preload points it here).
func newHTTPServer(h http.Handler) *http.Server {
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, Protocols: new(http.Protocols)}
	srv.Protocols.SetHTTP1(true)
	srv.Protocols.SetUnencryptedHTTP2(true)
	return srv
}

func (s *Server) banner() {
	base := s.Local.BaseURL()
	scheduled, onSchedule := 0, 0
	for _, r := range s.Bus.Rules() {
		if r.Schedule != nil {
			scheduled++
			if r.Enabled {
				onSchedule++
			}
		}
	}
	logx.Printf("localaws", "listening on %s  (dashboard %s/_localaws/, or `localaws tui`)", base, base)
	logx.Printf("localaws", "%d functions, %d queues, %d SQS→Lambda mappings, %d recorded partner APIs", len(s.Manifest.Functions), len(s.SQS.Names()), len(s.mappings), len(s.replayServices))
	if onSchedule == 0 {
		logx.Printf("localaws", "%d schedules are off (run one with `localaws schedule run <function>`, or serve --schedules)", scheduled)
	} else {
		logx.Printf("localaws", "%d of %d schedules are running", onSchedule, scheduled)
	}
	if s.bridge == nil {
		logx.Printf("localaws", "postgres bridge is off")
	}
	if s.Sync != nil {
		logx.Printf("localaws", "HubSpot is kept in step with the database's mirror tables (`localaws hubspot sync`)")
	}
	logx.Printf("localaws", "state is kept in %s", s.Local.DataDir)
}

// watchCode restarts warm functions after a rebuild (the watch paths change),
// once the output has stopped changing so a long build restarts them once.
func (s *Server) watchCode(ctx context.Context) {
	var settled, last string
	for {
		fingerprint := s.codeFingerprint()
		switch {
		case settled == "":
			settled = fingerprint
		case fingerprint != settled && fingerprint == last:
			logx.Printf("localaws", "build output changed; warm functions cold-start on their next event")
			s.Lambda.CodeChanged()
			settled = fingerprint
		}
		last = fingerprint
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (s *Server) codeFingerprint() string {
	var newest time.Time
	files := 0
	for _, p := range s.Local.Watch {
		_ = filepath.WalkDir(s.Local.RepoPath(p), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			files++
			if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
				newest = info.ModTime()
			}
			return nil
		})
	}
	return fmt.Sprintf("%d/%d", files, newest.UnixNano())
}

// ServeHTTP routes a request to the right emulator by its shape.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = s.pathStyle(r)
	if status, reason := s.checkAccess(r); status != 0 {
		logx.Warnf("localaws", "refused %s %s: %s", r.Method, r.URL.Path, reason)
		writeErr(w, status, errors.New(reason))
		return
	}
	route, handler := s.route(r)
	if s.noteIntercepted(r, route) {
		r = s3.MarkServerSide(r)
	}
	handler(w, r)
}

// pathStyle turns a virtual-hosted request for a bucket on localaws's own
// host (<bucket>.localaws:4566, as the AWS SDK addresses it given that
// endpoint, or a presigned URL a browser opens) into the path-style request
// the S3 emulator serves.
func (s *Server) pathStyle(r *http.Request) *http.Request {
	if s.Local == nil {
		return r
	}
	base := s.Local.BaseURL()
	bucket, ok := intercept.BaseS3Bucket(r.Host, base)
	if !ok {
		return r
	}
	u, err := url.Parse(base)
	if err != nil {
		return r
	}
	out := *r
	routed := *r.URL
	routed.Path = "/" + bucket + r.URL.Path
	if r.URL.RawPath != "" {
		routed.RawPath = "/" + bucket + r.URL.RawPath
	}
	out.URL = &routed
	out.Host = u.Host
	return &out
}

// route names the emulator a request is for, and its handler.
func (s *Server) route(r *http.Request) (string, http.HandlerFunc) {
	path := r.URL.Path
	target := r.Header.Get("X-Amz-Target")
	switch {
	case strings.HasPrefix(path, "/_localaws"):
		return "localaws", s.internal
	case strings.HasPrefix(path, "/2015-03-31/functions/"):
		return "lambda", s.lambdaAPI.ServeInvoke
	case strings.HasPrefix(path, "/lambda-url/"):
		return "lambda", s.lambdaAPI.ServeFunctionURL
	case strings.HasPrefix(target, "AmazonSQS."):
		return "sqs", s.sqsAPI.ServeHTTP
	case strings.HasPrefix(target, "secretsmanager."):
		return "secretsmanager", s.secretsAPI.ServeHTTP
	case strings.HasPrefix(target, "TrentService."):
		return "kms", s.kmsAPI.ServeHTTP
	case strings.HasPrefix(target, "AWSEvents."):
		return "events", s.eventsAPI.ServeHTTP
	case strings.HasPrefix(path, "/_slack/"):
		return "slack", s.slackAPI.ServeHTTP
	case strings.HasPrefix(path, "/_twilio/"):
		return "twilio", s.twilioAPI.ServeHTTP
	case strings.HasPrefix(path, "/_hubspot/"):
		return "hubspot", s.HubSpot.ServeHTTP
	case strings.HasPrefix(path, "/_push/"):
		return "push", s.pushAPI.ServeHTTP
	case strings.HasPrefix(path, googleauth.Prefix+"/"):
		return "google-oauth", s.googleOAuth.ServeHTTP
	case strings.HasPrefix(path, "/_nylas/"):
		return "nylas", s.Nylas.ServeHTTP
	case strings.HasPrefix(path, "/_hooks/"):
		return "hooks", s.Hooks.ServeHTTP
	case strings.HasPrefix(path, "/_replay/"):
		return "replay", s.Replay.ServeHTTP
	case strings.HasPrefix(path, "/_persona/"):
		return "persona", s.Webhooks.Persona.ServeHTTP
	case strings.HasPrefix(path, "/_plaid/"):
		return "plaid", s.Webhooks.Plaid.ServeHTTP
	case strings.HasPrefix(path, fragment.Prefix+"/"):
		return "fragment", s.Fragment.ServeHTTP
	case strings.HasPrefix(path, increase.Prefix+"/"):
		return "increase", s.Increase.ServeHTTP
	case strings.HasPrefix(path, checkout.Prefix+"/"):
		return "checkout", s.Checkout.ServeHTTP
	case strings.HasPrefix(path, dineup.Prefix+"/"):
		return "dineup", s.DineUp.ServeHTTP
	case strings.HasPrefix(path, traces.Prefix+"/"):
		return "traces", s.Traces.ServeHTTP
	case strings.HasPrefix(path, opensearch.Prefix+"/") || path == opensearch.Prefix:
		return "opensearch", s.OpenSearch.ServeHTTP
	case strings.HasPrefix(path, frankfurter.Prefix+"/"):
		return "frankfurter", s.fxRates.ServeHTTP
	case strings.HasPrefix(path, "/v1/"):
		return "stripe", s.Stripe.ServeHTTP
	case strings.HasPrefix(path, "/v3/"):
		return "sendgrid", s.mail.ServeHTTP
	}
	return "s3", s.s3API.ServeHTTP
}

// s3Fallbacks are the buckets whose missing keys are read from their public
// URL, with variables expanded from the env files and the shell.
func (s *Server) s3Fallbacks() map[string]string {
	lookup := func(name string) string {
		if v := s.FileEnv[name]; v != "" {
			return v
		}
		return os.Getenv(name)
	}
	out := map[string]string{}
	for bucket, public := range s.Local.S3.Fallback {
		b, okBucket := intercept.Expand(bucket, lookup)
		u, okURL := intercept.Expand(public, lookup)
		if !okBucket || !okURL {
			logx.Warnf("s3", "s3.fallback.%s names a variable the env files don't set; it is off", bucket)
			continue
		}
		out[b] = u
	}
	return out
}

func (s *Server) noteFallback(r *http.Request, bucket, key, url string, fetched bool) {
	how := "redirected"
	if fetched {
		how = "fetched"
	}
	logx.Printf("s3", "%s/%s is not here; %s %s", bucket, key, how, url)
	s.egress.add(EgressRecord{Decision: EgressFallback, Target: "s3 " + how, Host: hostOf(url), Method: r.Method, Path: "/" + key})
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Hostname()
	}
	return raw
}

// FunctionURL is the local URL of a function's function URL.
func (s *Server) FunctionURL(name string) string {
	if resolved, ok := s.Lambda.Resolve(name); ok {
		name = resolved
	}
	return s.Local.BaseURL() + "/lambda-url/" + name + "/"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

var errNotFound = errors.New("not found")

// increaseSeed expands the ${VAR}s in localaws.json's Increase ids from the
// env files, the shell and envDefaults, the order the functions see them in,
// so the seeded accounts are the ones the code's environment names. An id
// naming an unset variable is made up.
func (s *Server) increaseSeed() increase.Seed {
	lookup := func(name string) string {
		if v := s.FileEnv[name]; v != "" {
			return v
		}
		if v := os.Getenv(name); v != "" {
			return v
		}
		return s.Local.EnvDefaults[name]
	}
	expand := func(field string, v *string) {
		if out, ok := intercept.Expand(*v, lookup); ok {
			*v = out
		} else {
			logx.Warnf("increase", "increase.%s %q names a variable nothing sets; a new id stands in", field, *v)
			*v = ""
		}
	}
	seed := s.Local.Increase
	seed.Programs = append([]increase.SeedProgram(nil), seed.Programs...)
	for i := range seed.Programs {
		expand("programs.id", &seed.Programs[i].ID)
	}
	seed.Entities = append([]increase.SeedEntity(nil), seed.Entities...)
	for i := range seed.Entities {
		expand("entities.id", &seed.Entities[i].ID)
	}
	seed.Accounts = append([]increase.SeedAccount(nil), seed.Accounts...)
	for i := range seed.Accounts {
		acct := &seed.Accounts[i]
		expand("accounts.id", &acct.ID)
		expand("accounts.entityId", &acct.EntityID)
		expand("accounts.programId", &acct.ProgramID)
		acct.AccountNumbers = append([]increase.SeedAccountNumber(nil), acct.AccountNumbers...)
		for j := range acct.AccountNumbers {
			expand("accounts.accountNumbers.id", &acct.AccountNumbers[j].ID)
		}
	}
	seed.ExternalAccounts = append([]increase.SeedExternalAccount(nil), seed.ExternalAccounts...)
	for i := range seed.ExternalAccounts {
		expand("externalAccounts.id", &seed.ExternalAccounts[i].ID)
	}
	return seed
}
