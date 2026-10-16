package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"unsafe"

	"github.com/semper-aviation/localaws/internal/config"
	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/replay"
	"github.com/semper-aviation/localaws/internal/server"
)

// exitCode ends localaws with a child's exit status, printing nothing.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// runCommand is `localaws run [--] <cmd…>`: the command runs with the
// variables `localaws env` prints and the intercept preload, so its outbound
// HTTP reaches localaws whatever its env file says.
func runCommand(local *config.Local, c *client, args []string) error {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		return errors.New("usage: localaws run [--] <command> [args…]")
	}
	// The command's requests would land in another checkout's localaws.
	if err := c.checkOwner(true); err != nil {
		return err
	}
	if _, err := c.status(); err != nil {
		if errors.Is(err, errNotRunning) {
			return fmt.Errorf("localaws is not running at %s; start it first with `localaws serve` (in another terminal), then run this again", local.BaseURL())
		}
		return err
	}
	preload, err := intercept.Write(filepath.Join(local.DataDir, "runtime"))
	if err != nil {
		return err
	}
	env, err := runEnv(local, os.Environ(), preload, strings.Join(args, " "))
	if err != nil {
		return err
	}
	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	cmd := exec.Command(path, args[1:]...)
	cmd.Env = env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		for sig := range signals {
			// Ctrl-C at the terminal reaches the whole foreground group, the
			// command included; sending it again would make many tools
			// (nodemon, yarn) quit at once instead of shutting down.
			if sig == syscall.SIGINT && terminalSignalled() {
				continue
			}
			_ = cmd.Process.Signal(sig)
		}
	}()
	err = cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exit):
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return exitCode(128 + int(status.Signal()))
		}
		return exitCode(exit.ExitCode())
	}
	return err
}

// terminalSignalled reports whether this process is in the terminal's
// foreground group, where a SIGINT came from the terminal and reached the
// child already.
func terminalSignalled() bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	return errno == 0 && int(pgrp) == syscall.Getpgrp()
}

// runEnv is the command's environment: the parent's, then everything
// `localaws env` prints, dummy AWS credentials (unless awsCredentials is
// inherit), the preload's settings and NODE_OPTIONS requiring it.
func runEnv(local *config.Local, parent []string, preload, process string) ([]string, error) {
	env := map[string]string{}
	for _, kv := range parent {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	parentEnv := maps.Clone(env)
	fileEnv := server.LoadEnvFiles(local, false)
	services := server.ReplayServices(local, fileEnv, replay.LoadUpstreams(server.UpstreamsFile(local)))
	var keys []string
	set := func(k, v string) {
		env[k] = v
		keys = append(keys, k)
	}
	for _, v := range server.ServiceEnv(local, services, false) {
		set(v.Key, v.Value)
	}
	appEnv := maps.Clone(fileEnv)
	if app, ok := readEnvFile(local, local.AppEnvFile); ok {
		appEnv = app
	}
	// A key the command's own environment sets (Docker Compose's, say) is not
	// missing either, as for the functions.
	for k, v := range parentEnv {
		if appEnv[k] == "" {
			appEnv[k] = v
		}
	}
	for _, v := range server.MissingDefaults(local, appEnv) {
		set(v.Key, v.Value)
	}
	dummy := local.AWSCredentials != "inherit"
	if dummy {
		for k := range env {
			if strings.HasPrefix(k, "AWS_CONTAINER_") {
				delete(env, k)
			}
		}
		for _, k := range []string{"AWS_PROFILE", "AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN"} {
			delete(env, k)
		}
		set("AWS_ACCESS_KEY_ID", "localaws")
		set("AWS_SECRET_ACCESS_KEY", "localaws")
	}
	cfg := server.InterceptConfig(local)
	cfg.Process = process
	cfg.Env = map[string]*string{}
	for _, k := range keys {
		v := env[k]
		cfg.Env[k] = &v
	}
	if dummy {
		for _, k := range []string{"AWS_PROFILE", "AWS_SESSION_TOKEN", "AWS_SECURITY_TOKEN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_ARN"} {
			cfg.Env[k] = nil
		}
	}
	env[intercept.EnvVar] = cfg.Encode()
	env["NODE_OPTIONS"] = intercept.NodeOptions(env["NODE_OPTIONS"], preload)
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out, nil
}

// egress lists the hosts the intercepted processes contacted.
func (c *client) egressHosts(args []string) error {
	var out struct {
		Hosts []server.EgressHost `json:"hosts"`
	}
	if err := c.get("/_localaws/api/egress", &out); err != nil {
		return err
	}
	if len(out.Hosts) == 0 {
		fmt.Println("No outbound requests yet (functions, and commands started with `localaws run`, report theirs).")
		return nil
	}
	return table("WHEN\tDECISION\tTARGET\tHOST\tCOUNT\tLAST REQUEST\tBY", func(w *tabwriter.Writer) {
		for _, h := range out.Hosts {
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s %s\t%s\n", shortTime(h.Last), h.Decision, orDash(h.Target), h.Host, h.Count, h.Method, truncate(h.Path, 40), truncate(strings.Join(h.Processes, ", "), 40))
		}
	})
}
