// localaws runs a project's Lambdas locally with the services they use:
// Lambda (Invoke + function URLs), SQS, S3, EventBridge schedules and S3
// events, KMS, a Postgres stand-in for RDS's aws_lambda extension, and fakes
// for SendGrid, Slack, Twilio, push notifications, Stripe, HubSpot, Nylas and
// outbound webhooks, plus record/replay for partner APIs. See README.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/semper-aviation/localaws/internal/cdk"
	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/logx"
	"github.com/semper-aviation/localaws/internal/pgbridge"
	"github.com/semper-aviation/localaws/internal/replay"
	"github.com/semper-aviation/localaws/internal/server"
)

// version is set at release time (-ldflags "-X main.version=v1.2.3").
var version = "dev"

const usage = `localaws — run your Lambdas and the services they call, locally

Run it
  localaws serve [--schedules] [--no-postgres]   start the emulator (foreground)
  localaws tui                                    interactive terminal UI
  localaws doctor                                 check builds, env files and the server
  localaws env                                    lines for your app's env file
  localaws run [--] <command…>                    run your app with those variables and the intercept
                                                  preload: its outbound HTTP reaches localaws, no code changes
  localaws status                                 one-screen summary
  localaws manifest [--refresh]                   build the manifest from the CDK synth (manifest.synth)

Functions
  localaws functions                              every function and what triggers it
  localaws invoke <function> [json|@file] [--event]
  localaws logs [function] [-n 20]                recent invocations
  localaws logs <request-id>                      one invocation: event, logs, response
  localaws rerun <request-id>                     run an invocation's event again
  localaws url <function>                         a webhook function's local URL
  localaws schedule ls | run <function>

Queues
  localaws sqs ls | peek <q> | purge <q> | redrive <dlq>
  localaws sqs send <queue> [json|@file] [--group id] [--dedup id]

What the code sent (nothing leaves your machine)
  localaws egress                                 every host the code contacted: routed here, allowed, or blocked
  localaws outbox [mail|slack|sms|push|webhook] [-n 20]
  localaws mail | slack | sms | push              shortcuts for outbox <kind>
  localaws show <id>                              one captured message in full
  localaws outbox clear [kind]

Webhooks into the local webhook functions (signed like the real thing)
  localaws webhook stripe [event] [pi_…|latest] [--body @object.json]
  localaws webhook twilio [status] [SM…|latest]
  localaws webhook sendgrid [event] [message-id|latest]
  localaws webhook persona|cko|plaid [event] [--body @file]
  localaws webhook dineup [event|ping] [flight|latest] [--body @file]
  localaws webhook nylas [event] [message-id|latest] [--body @file]
  localaws webhook ls [provider]                  the external events each provider can simulate (the Events tab)
  localaws webhook run <provider> <action> [field=value…]
      e.g. run stripe refund amount=500 · run persona inquiry status=approved referenceId=usr1
  localaws hooks ls | respond <name> <status> [body]   what a catch-all hook answers

Inbound email (the local Nylas: stored, then a signed message.created to the Nylas webhook function)
  localaws email send --to <inbox> --from <address> [--subject s] [--body text|@file] [--html]
      [--cc a]… [--attach file]… [--reply-to <message id>] [--folder SENT] [--delay s] [--read-after s] [--truncated]
  localaws email ls [inbox] | show <id> | grants | read|unread <id> | webhook <id> [event]
  localaws email webhook <id> message.opened|thread.replied|message.bounce_detected|message.send_failed|message.deleted [field=value…]
                                               what happened to a sent message since, as Nylas reports it
  localaws email grant <id|email> invalid|valid|delete   a grant expires, is restored or deleted (and says so)
  localaws email fail [429|500|502|504|hang|drop|off] [count]   what the code's next POST …/messages/send meets

Scenarios (localaws.json scenarios: events that reach the project without a webhook)
  localaws scenario ls | show <name> | runs [name]
  localaws scenario run <name> [key=value]... [--dry-run] [--json]

Service fakes
  localaws hubspot ls [type [search]] | show <type> <id> | links <type> <id> | schema
  localaws hubspot new <type> [id] key=value… | set <type> <id> key=value… (key= clears)
  localaws hubspot archive <type> <id> | put <type> <id> key=value… (seed, unchecked)
  localaws hubspot associate|unassociate <type> <id> <to-type> <to-id> [association type id or label…]
  localaws hubspot sync [status] | import | export   HubSpot ↔ the database's mirror tables (hubspot.sync)
  localaws stripe ls
  localaws stripe next [outcome]                  the next confirmation's outcome, whatever its token:
      succeed | decline | insufficient_funds | lost_card | stolen_card |
      expired_card | incorrect_cvc | processing_error | 3ds | processing
  localaws fragment [ls] | api <METHOD> <path> [json|@file]   Fragment's invoices, transactions, ledger
  localaws fragment pay <account> <dollars> [--method Wire|ACH|RTP] [--from name] [--invoice id --user party] [--tag k=v]…
      a payment arrives, as a bank integration records it (unallocated unless --invoice and --user)
  localaws fragment entry <type> [--version n] [--posted iso] key=value…   post a Fragment ledger entry
  localaws increase [ls] | api <METHOD> <path> [json|@file]   Increase's accounts, balances, transfers
  localaws increase arrive <account> <dollars> [--rail wire|ach|rtp] [--from name]   money arrives (an inbound transfer)
  localaws increase fund <account> <dollars> | settle|return <ach id> | complete <rtp id> | submit <wire id>
  localaws dineup [ls] | airport <code> on|off    DineUp's flights, what each owes; whether an airport has catering
  localaws dineup order <flight> [order=<id>] [status=…] [amount=64.13] [paidBy=broker]   a flyer's order is placed or moves on (and the webhook)
  localaws dineup webhook <flight> [event] [sequence=n] [invoicedAmount=…] | ping        a signed delivery about a flight, or a test one
  localaws traces [ls] [--q text] [--service name] [--errors]   the traces the app exported (OTLP), newest first
  localaws traces show <trace id> [--json]        one trace as a tree of spans, with their attributes
  localaws replay ls | mode <VAR|all> <auto|replay|record|passthrough> | clear <VAR|all>
  localaws replay fail <VAR> <status|off> [count]  next requests answer status (an outage)
  localaws reset [component|all]                  forget saved state
  localaws db install                             install the trigger shim without serving
  localaws version

Function names may omit the environment suffix (payment-update-notifications).
Global flag: --config <path to localaws.json>, or --config=<path> (default: found from the working directory)`

func main() {
	configPath, args, err := globalArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "localaws:", err)
		os.Exit(2)
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Println(usage)
		return
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Println(version)
		return
	}
	if err := run(configPath, args[0], args[1:]); err != nil {
		var code exitCode
		if errors.As(err, &code) {
			os.Exit(int(code))
		}
		fmt.Fprintln(os.Stderr, "localaws:", err)
		os.Exit(1)
	}
}

// globalArgs takes --config <path> or --config=<path> out of args.
func globalArgs(args []string) (string, []string, error) {
	rest := make([]string, 0, len(args))
	configPath := ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--config":
			if i+1 >= len(args) {
				return "", nil, errors.New("--config needs the path to localaws.json")
			}
			configPath = args[i+1]
			i++
		case strings.HasPrefix(a, "--config="):
			configPath = strings.TrimPrefix(a, "--config=")
			if configPath == "" {
				return "", nil, errors.New("--config needs the path to localaws.json")
			}
		default:
			rest = append(rest, a)
		}
	}
	return configPath, rest, nil
}

func run(configPath, command string, args []string) error {
	if configPath == "" {
		found, err := config.Find()
		if err != nil {
			return err
		}
		configPath = found
	}
	local, err := config.LoadLocal(configPath)
	if err != nil {
		return err
	}
	switch command {
	case "manifest":
		return manifestCommand(local, args)
	case "serve":
		if err := refreshManifest(local); err != nil {
			return err
		}
	}
	// Only these read the manifest; the rest talk to the server, so `env`
	// works before a synth manifest is first built.
	var manifest *config.Manifest
	switch command {
	case "serve", "doctor", "url", "db":
		manifest, err = config.LoadManifest(local)
		if errors.Is(err, config.ErrManifestNotBuilt) && command == "doctor" {
			// Doctor only reads; it reports the missing build itself.
			manifest, err = &config.Manifest{SchemaVersion: config.ManifestSchemaVersion}, nil
		}
		if err != nil {
			return err
		}
	}
	c := &client{base: local.BaseURL(), dataDir: local.DataDir}

	switch command {
	case "serve":
		return serve(local, manifest, args)
	case "tui":
		return runTUI(local.BaseURL(), local.DataDir)
	case "doctor":
		return doctor(local, manifest, c)
	case "env":
		return printEnv(local)
	case "run":
		return runCommand(local, c, args)
	case "egress":
		return c.egressHosts(args)
	case "status":
		return c.summary()
	case "functions", "fns":
		return c.functions()
	case "invoke":
		return c.invoke(args)
	case "logs":
		return c.logs(args)
	case "rerun":
		return c.rerun(args)
	case "url":
		return c.url(args, manifest.Environment)
	case "schedule", "schedules":
		return c.schedule(args)
	case "sqs":
		return c.sqs(local, args)
	case "outbox":
		return c.outbox(args)
	case "mail", "slack", "sms", "push":
		return c.outbox(append([]string{command}, args...))
	case "show":
		return c.show(args)
	case "webhook":
		return c.webhook(args)
	case "hooks":
		return c.hooks(args)
	case "email":
		return c.email(args)
	case "scenario", "scenarios":
		return c.scenario(args)
	case "hubspot":
		return c.hubspot(args)
	case "stripe":
		return c.stripe(args)
	case "fragment":
		return c.fragment(args)
	case "increase":
		return c.increase(args)
	case "dineup":
		return c.dineup(args)
	case "traces":
		return c.traces(args)
	case "replay":
		return c.replay(args)
	case "reset":
		return c.reset(local, args)
	case "db":
		return dbInstall(local, manifest, args)
	}
	return fmt.Errorf("unknown command %q\n\n%s", command, usage)
}

func serve(local *config.Local, manifest *config.Manifest, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	schedules := fs.Bool("schedules", false, "run cron/rate schedules")
	noPostgres := fs.Bool("no-postgres", false, "do not install or run the postgres trigger bridge")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opts := server.Options{NoPostgres: *noPostgres}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "schedules" {
			opts.Schedules = schedules
		}
	})
	srv, err := server.New(local, manifest, opts)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if local.Manifest.Synth != nil {
		go cdk.Watch(ctx, local, 3*time.Second, func() {
			logx.Warnf("localaws", "the infrastructure code changed: restart serve to rebuild the manifest (or run `localaws manifest`)")
		})
	}
	return srv.Run(ctx)
}

// refreshManifest rebuilds a synth manifest before serving when it is
// missing or stale. A failed build with a manifest to fall back on serves
// that one rather than nothing.
func refreshManifest(local *config.Local) error {
	if local.Manifest.Synth == nil {
		return nil
	}
	status, err := cdk.Check(local)
	if err != nil {
		return err
	}
	if !status.Stale {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	logx.Printf("localaws", "building the manifest (%s): %s", status.Reason, synthDescription(local))
	start := time.Now()
	m, err := cdk.Build(ctx, local)
	if err != nil {
		if status.Built && ctx.Err() == nil {
			logx.Warnf("localaws", "%v", err)
			logx.Warnf("localaws", "serving the manifest built %s instead", builtAt(status))
			return nil
		}
		return err
	}
	for _, w := range m.Warnings {
		logx.Warnf("localaws", "%s", w)
	}
	logx.Printf("localaws", "built the manifest in %s", time.Since(start).Round(100*time.Millisecond))
	return nil
}

// manifestCommand builds a synth manifest that is missing or stale (or,
// with --refresh, regardless) and summarises it.
func manifestCommand(local *config.Local, args []string) error {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	refresh := fs.Bool("refresh", false, "rebuild even if the sources have not changed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	summary := func(m *config.Manifest) string {
		return fmt.Sprintf("%d functions, %d queues, %d event source mappings, %d rules, %d buckets",
			len(m.Functions), len(m.Queues)-len(local.ExtraQueues), len(m.EventSourceMappings), len(m.Rules), len(m.Buckets)-len(local.ExtraBuckets))
	}
	if local.Manifest.Synth == nil {
		m, err := config.LoadManifest(local)
		if err != nil {
			return err
		}
		fmt.Printf("%s: %s\n(a file, so there is nothing to build; manifest.synth builds one from the CDK synth)\n", local.Manifest.Path, summary(m))
		return nil
	}
	status, err := cdk.Check(local)
	if err != nil {
		return err
	}
	if !*refresh && !status.Stale {
		m, err := config.LoadManifest(local)
		if err != nil {
			return err
		}
		fmt.Printf("%s is up to date (built %s): %s\n", local.Manifest.Path, builtAt(status), summary(m))
		return nil
	}
	reason := status.Reason
	if *refresh {
		reason = "--refresh"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "building the manifest (%s): %s\n", reason, synthDescription(local))
	start := time.Now()
	built, err := cdk.Build(ctx, local)
	if err != nil {
		if status.Built {
			return fmt.Errorf("%w\n(the manifest built %s is still in place)", err, builtAt(status))
		}
		return err
	}
	for _, w := range built.Warnings {
		fmt.Println("  !", w)
	}
	m, err := config.LoadManifest(local)
	if err != nil {
		return err
	}
	fmt.Printf("wrote %s in %s: %s\n", local.Manifest.Path, time.Since(start).Round(100*time.Millisecond), summary(m))
	fmt.Println("a running `localaws serve` uses it once restarted")
	return nil
}

func synthDescription(local *config.Local) string {
	if s := local.Manifest.Synth; s.Command != "" {
		return s.Command
	}
	return "templates in " + local.Manifest.Synth.Dir
}

func builtAt(status cdk.Status) string {
	if status.BuiltAt.IsZero() {
		return "earlier"
	}
	return status.BuiltAt.Local().Format("Jan 2 15:04")
}

func printEnv(local *config.Local) error {
	fileEnv := server.LoadEnvFiles(local, false)
	services := server.ReplayServices(local, fileEnv, replay.LoadUpstreams(server.UpstreamsFile(local)))
	target := "your app's env file"
	if local.AppEnvFile != "" {
		target = local.AppEnvFile
	}
	fmt.Printf("# localaws — add to %s so the app talks to localaws.\n", target)
	fmt.Println("# Remove these lines to talk to the real services again.")
	for _, v := range server.ServiceEnv(local, services, false) {
		fmt.Printf("%s=%s\n", v.Key, v.Value)
	}
	// The app reads only its own env file, so the placeholders are what that
	// file leaves empty, whatever the functions' other env files hold.
	appEnv := fileEnv
	if env, ok := readEnvFile(local, local.AppEnvFile); ok {
		appEnv = env
	}
	if defaults := server.MissingDefaults(local, appEnv); len(defaults) > 0 {
		fmt.Println("# Placeholders for keys your env file leaves empty; the fakes never check them.")
		for _, v := range defaults {
			fmt.Printf("%s=%s\n", v.Key, v.Value)
		}
	}
	fmt.Println("# The SDK still signs requests. With no AWS credentials on this machine, uncomment")
	fmt.Println("# these (localaws ignores signatures); they replace real ones for Bedrock and the like.")
	fmt.Println("# AWS_ACCESS_KEY_ID=localaws")
	fmt.Println("# AWS_SECRET_ACCESS_KEY=localaws")
	return nil
}

// readEnvFile parses one repo-relative env file; false when it is unset or
// cannot be read.
func readEnvFile(local *config.Local, file string) (map[string]string, bool) {
	if file == "" {
		return nil, false
	}
	raw, err := os.ReadFile(local.RepoPath(file))
	if err != nil {
		return nil, false
	}
	return config.ParseDotenv(string(raw)), true
}

func dbInstall(local *config.Local, manifest *config.Manifest, args []string) error {
	if len(args) != 1 || args[0] != "install" {
		return errors.New("usage: localaws db install")
	}
	url := local.Postgres.URL
	if url == "" {
		var err error
		if url, err = pgbridge.URLFromEnv(server.LoadEnvFiles(local, false)); err != nil {
			return err
		}
	}
	immediate, err := pgbridge.Install(context.Background(), url, server.PostgresSettings(local, manifest))
	if err != nil {
		return err
	}
	if immediate {
		fmt.Println("installed the aws_lambda shim on", pgbridge.Redacted(url), "(invocations recorded immediately, through dblink)")
	} else {
		fmt.Println("installed the aws_lambda shim on", pgbridge.Redacted(url))
	}
	return nil
}
