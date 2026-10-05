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

	"github.com/semper-aviation/localaws/internal/config"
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
  localaws status                                 one-screen summary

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
  localaws outbox [mail|slack|sms|push|webhook] [-n 20]
  localaws mail | slack | sms | push              shortcuts for outbox <kind>
  localaws show <id>                              one captured message in full
  localaws outbox clear [kind]

Webhooks into the local webhook functions (signed like the real thing)
  localaws webhook stripe [event] [pi_…|latest] [--body @object.json]
  localaws webhook twilio [status] [SM…|latest]
  localaws webhook sendgrid [event] [message-id|latest]
  localaws webhook persona|cko|plaid [event] [--body @file]
  localaws webhook nylas [event] [message-id|latest] [--body @file]
  localaws webhook ls [provider]                  the external events each provider can simulate (the Events tab)
  localaws webhook run <provider> <action> [field=value…]
      e.g. run stripe refund amount=500 · run persona inquiry status=approved referenceId=usr1
  localaws hooks ls | respond <name> <status> [body]   what a catch-all hook answers

Inbound email (the local Nylas: stored, then a signed message.created to the Nylas webhook function)
  localaws email send --to <inbox> --from <address> [--subject s] [--body text|@file] [--html]
      [--cc a]… [--attach file]… [--reply-to <message id>] [--folder SENT] [--delay s] [--read-after s] [--truncated]
  localaws email ls [inbox] | show <id> | grants | read|unread <id> | webhook <id> [event]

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
	local, manifest, err := config.Load(configPath)
	if err != nil {
		return err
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
	return srv.Run(ctx)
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
