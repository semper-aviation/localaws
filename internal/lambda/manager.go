// Package lambda runs Node.js handlers the way Lambda does: one long-lived
// process per execution environment, driven over the Lambda Runtime API.
package lambda

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/semper-aviation/localaws/internal/logx"
)

//go:embed bootstrap.cjs
var bootstrapSource []byte

// Invocation payload limits: 6 MB each way for a synchronous invocation,
// 1 MB for an Event (raised from 256 KB in 2025).
// https://docs.aws.amazon.com/lambda/latest/dg/gettingstarted-limits.html
const (
	MaxSyncPayloadBytes  = 6 * 1024 * 1024
	MaxAsyncPayloadBytes = 1024 * 1024
	queueCapacity        = 10000
)

// Spec is one function as localaws runs it.
type Spec struct {
	Name        string
	Stack       string
	Handler     string // "<module path relative to TaskRoot>.<export>"
	TaskRoot    string
	Timeout     time.Duration
	MemoryMB    int
	Concurrency int
	Env         []string
	FunctionURL bool
	Disabled    bool
}

// Result is the outcome of one invocation.
type Result struct {
	RequestID     string
	Payload       []byte
	FunctionError string // "" on success, "Unhandled" otherwise
	ErrorType     string
	ErrorMessage  string
	Duration      time.Duration
	Logs          []string
}

// Failed reports whether the function errored.
func (r *Result) Failed() bool { return r.FunctionError != "" }

// Options configures a Manager.
type Options struct {
	Node             string
	NodeArgs         []string
	DataDir          string
	Region           string
	Account          string
	Environment      string
	AsyncRetryDelays []time.Duration
	// BuildCommand is suggested when a handler has not been built.
	BuildCommand string
	// NoFreeze keeps idle environments running. Lambda freezes them, so
	// work a handler leaves running (an un-awaited promise, a timer) stalls
	// until the next event; turn it off to attach a debugger.
	NoFreeze bool
	// InitTimeout is how long INIT may take before Lambda retries it within
	// the first invocation; 10s when zero.
	InitTimeout time.Duration
	// IdleTimeout recycles a warm environment that has waited this long for
	// an event, as Lambda reclaims idle environments: each is a Node process
	// holding its memory, frozen or not. The next event cold-starts. Zero
	// keeps environments until the code changes or localaws stops.
	IdleTimeout time.Duration
}

// Lambda gives INIT 10 seconds, then retries it as part of the first
// invocation, under the function's timeout.
// https://docs.aws.amazon.com/lambda/latest/dg/lambda-runtime-environment.html#runtimes-lifecycle-ib
const defaultInitTimeout = 10 * time.Second

// ErrUnknownFunction is returned for a name no stack defines.
var ErrUnknownFunction = errors.New("function not found")

// RequestTooLargeError is a payload over its invocation type's limit.
type RequestTooLargeError struct{ Limit int }

func (e *RequestTooLargeError) Error() string {
	return fmt.Sprintf("Request must be smaller than %d bytes for the InvokeFunction operation", e.Limit)
}

// Manager owns every function's workers and invocation queue.
type Manager struct {
	opts      Options
	bootstrap string
	mu        sync.Mutex
	functions map[string]*function
	History   *History
	version   atomic.Int64
	closed    atomic.Bool
	stop      chan struct{}
}

// NewManager writes the runtime bootstrap and starts the worker reconciler.
func NewManager(opts Options) (*Manager, error) {
	dir := filepath.Join(opts.DataDir, "runtime")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	bootstrap := filepath.Join(dir, "bootstrap.cjs")
	if err := os.WriteFile(bootstrap, bootstrapSource, 0o644); err != nil {
		return nil, err
	}
	m := &Manager{
		opts:      opts,
		bootstrap: bootstrap,
		functions: map[string]*function{},
		History:   NewHistory(300),
		stop:      make(chan struct{}),
	}
	go m.reconcile()
	return m, nil
}

// Register adds a function.
func (m *Manager) Register(spec Spec) {
	if spec.Concurrency <= 0 {
		spec.Concurrency = 1
	}
	// Lambda's defaults for a function that sets neither.
	if spec.Timeout <= 0 {
		spec.Timeout = 3 * time.Second
	}
	if spec.MemoryMB <= 0 {
		spec.MemoryMB = 128
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.functions[spec.Name] = &function{
		m:       m,
		spec:    spec,
		queue:   make(chan *invocation, queueCapacity),
		workers: map[*worker]struct{}{},
	}
}

// Resolve maps a name, ARN or environment-less name to a registered function.
func (m *Manager) Resolve(name string) (string, bool) {
	if strings.HasPrefix(name, "arn:") {
		if i := strings.Index(name, ":function:"); i >= 0 {
			name = name[i+len(":function:"):]
		}
	}
	if i := strings.Index(name, ":"); i >= 0 {
		name = name[:i] // drop a qualifier
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.functions[name]; ok {
		return name, true
	}
	withEnv := name + "-" + m.opts.Environment
	if _, ok := m.functions[withEnv]; ok {
		return withEnv, true
	}
	return name, false
}

// Spec returns a function's spec.
func (m *Manager) Spec(name string) (Spec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.functions[name]
	if !ok {
		return Spec{}, false
	}
	return f.spec, true
}

// Specs lists every function.
func (m *Manager) Specs() []Spec {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Spec, 0, len(m.functions))
	for _, f := range m.functions {
		out = append(out, f.spec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ARN returns a function's ARN.
func (m *Manager) ARN(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", m.opts.Region, m.opts.Account, name)
}

func (m *Manager) lookup(name string) (*function, error) {
	resolved, ok := m.Resolve(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownFunction, name)
	}
	m.mu.Lock()
	f := m.functions[resolved]
	m.mu.Unlock()
	if f.spec.Disabled {
		return nil, fmt.Errorf("function %s is disabled in localaws.json", resolved)
	}
	return f, nil
}

// Invoke runs one synchronous (RequestResponse) invocation.
func (m *Manager) Invoke(ctx context.Context, name string, payload []byte, source string) (*Result, error) {
	f, err := m.lookup(name)
	if err != nil {
		return nil, err
	}
	if len(payload) > MaxSyncPayloadBytes {
		return nil, &RequestTooLargeError{MaxSyncPayloadBytes}
	}
	return f.invoke(ctx, payload, source, ""), nil
}

// InvokeAsync queues an Event invocation. Like Lambda, a failed event is
// retried (twice by default) before it is given up on.
func (m *Manager) InvokeAsync(name string, payload []byte, source string, onDone func(*Result)) error {
	_, err := m.invokeAsync(name, payload, source, onDone)
	return err
}

// invokeAsync is InvokeAsync, returning the event's request ID. Every attempt
// keeps that ID, as Lambda's retries do. onDone is always called, with an
// error result when localaws stops before the event has run.
func (m *Manager) invokeAsync(name string, payload []byte, source string, onDone func(*Result)) (string, error) {
	f, err := m.lookup(name)
	if err != nil {
		return "", err
	}
	if len(payload) > MaxAsyncPayloadBytes {
		return "", &RequestTooLargeError{MaxAsyncPayloadBytes}
	}
	id := requestID()
	go func() {
		var res *Result
		delays := m.opts.AsyncRetryDelays
	attempts:
		for attempt := 0; ; attempt++ {
			label := source
			if attempt > 0 {
				label = fmt.Sprintf("%s, retry %d", source, attempt)
			}
			res = f.invoke(context.Background(), payload, label, id)
			if !res.Failed() || attempt >= len(delays) || m.closed.Load() {
				if res.Failed() && len(delays) > 0 && !m.closed.Load() {
					logx.Errorf(f.spec.Name, "async event failed %d times; Lambda would drop it now (these functions have no on-failure destination)", attempt+1)
				}
				break
			}
			logx.Warnf(f.spec.Name, "async event failed (%s); Lambda retries async events, retrying in %s", res.ErrorType, delays[attempt])
			select {
			case <-time.After(delays[attempt]):
			case <-m.stop:
				// The last attempt's failure stands; the retry never runs.
				break attempts
			}
		}
		if onDone != nil {
			onDone(res)
		}
	}()
	return id, nil
}

// CodeChanged makes every warm worker cold-start on its next invocation.
func (m *Manager) CodeChanged() {
	m.version.Add(1)
	m.mu.Lock()
	functions := make([]*function, 0, len(m.functions))
	for _, f := range m.functions {
		functions = append(functions, f)
	}
	m.mu.Unlock()
	for _, f := range functions {
		f.recycleIdle()
	}
}

// Shutdown kills every worker and fails every queued invocation, so nothing
// waits on an event that will never run.
func (m *Manager) Shutdown() {
	if !m.closed.CompareAndSwap(false, true) {
		return
	}
	close(m.stop)
	m.mu.Lock()
	functions := make([]*function, 0, len(m.functions))
	for _, f := range m.functions {
		functions = append(functions, f)
		f.mu.Lock()
		for w := range f.workers {
			w.kill()
		}
		f.mu.Unlock()
	}
	m.mu.Unlock()
	for _, f := range functions {
		f.drain()
	}
}

// reconcile starts workers for queued invocations the enqueue path missed.
func (m *Manager) reconcile() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			m.mu.Lock()
			functions := make([]*function, 0, len(m.functions))
			for _, f := range m.functions {
				functions = append(functions, f)
			}
			m.mu.Unlock()
			for _, f := range functions {
				f.ensureWorkers()
				if m.opts.IdleTimeout > 0 {
					f.recycleIdleFor(m.opts.IdleTimeout)
				}
			}
		}
	}
}

type function struct {
	m        *Manager
	spec     Spec
	queue    chan *invocation
	mu       sync.Mutex
	workers  map[*worker]struct{}
	starting int
	idle     atomic.Int32
	nextID   int
}

// invoke runs one invocation; id is its request ID, or "" for a new one.
func (f *function) invoke(ctx context.Context, payload []byte, source, id string) *Result {
	inv := newInvocation(f.spec.Name, payload, source)
	if id != "" {
		inv.id = id
	}
	inv.onFinish = f.m.History.changed
	f.m.History.add(inv)
	if f.m.closed.Load() {
		inv.finish(shutdownResult())
		return inv.result
	}
	select {
	case f.queue <- inv:
	default:
		inv.finish(errorResult("TooManyRequestsException", "localaws: too many queued invocations"))
		return inv.result
	}
	if f.m.closed.Load() {
		// Queued after Shutdown drained the queue.
		f.drain()
	}
	logx.Printf(f.spec.Name, "→ %s  %s", inv.short(), source)
	f.ensureWorkers()
	select {
	case <-inv.done:
	case <-ctx.Done():
		res := errorResult("Client.Cancelled", "the caller stopped waiting; the invocation keeps running")
		res.RequestID = inv.id
		return res
	}
	res := inv.result
	if res.Failed() {
		logx.Errorf(f.spec.Name, "← %s  %s: %s (%s)", inv.short(), res.ErrorType, truncate(res.ErrorMessage, 300), res.Duration.Round(time.Millisecond))
	} else {
		logx.Printf(f.spec.Name, "← %s  ok (%s)", inv.short(), res.Duration.Round(time.Millisecond))
	}
	return res
}

func (f *function) ensureWorkers() {
	if f.m.closed.Load() {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	need := len(f.queue) - int(f.idle.Load()) - f.starting
	for need > 0 && len(f.workers) < f.spec.Concurrency {
		if err := f.spawnLocked(); err != nil {
			logx.Errorf(f.spec.Name, "cannot start the Node runtime: %v", err)
			select {
			case inv := <-f.queue:
				inv.finish(errorResult("Runtime.ExitError", "localaws could not start node: "+err.Error()))
			default:
			}
			return
		}
		need--
	}
}

// drain fails every queued invocation; localaws is shutting down.
func (f *function) drain() {
	for {
		select {
		case inv := <-f.queue:
			inv.finish(shutdownResult())
		default:
			return
		}
	}
}

func shutdownResult() *Result {
	return errorResult("Localaws.Shutdown", "localaws stopped before this invocation ran")
}

// requeue puts back an invocation a worker took as it exited.
func (f *function) requeue(inv *invocation) {
	select {
	case f.queue <- inv:
	default:
		inv.finish(errorResult("TooManyRequestsException", "localaws: too many queued invocations"))
	}
	if f.m.closed.Load() {
		f.drain()
	}
	f.ensureWorkers()
}

// recycleIdle makes warm workers exit at their next /next, and kills those
// still in INIT on old code: one stuck there would never reach /next.
func (f *function) recycleIdle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	version := f.m.version.Load()
	for w := range f.workers {
		w.signalRecycle()
		w.mu.Lock()
		stale := !w.ready && w.version != version
		w.mu.Unlock()
		if stale {
			w.kill()
		}
	}
}

// recycleIdleFor makes workers that have waited at least d for an event exit,
// through the same path as recycleIdle: only a worker blocked in /next waits,
// so one running an invocation is never touched.
func (f *function) recycleIdleFor(d time.Duration) {
	cutoff := time.Now().Add(-d).UnixNano()
	f.mu.Lock()
	defer f.mu.Unlock()
	for w := range f.workers {
		if since := w.idleSince.Load(); since != 0 && since <= cutoff {
			w.signalRecycle()
		}
	}
}

// initTimeout is the INIT deadline: Lambda's 10s INIT phase plus the retry
// within the first invocation. None while a debugger may pause INIT.
func (f *function) initTimeout() time.Duration {
	debugging := func(args []string) bool {
		for _, a := range args {
			if strings.HasPrefix(a, "--inspect") {
				return true
			}
		}
		return false
	}
	if debugging(f.m.opts.NodeArgs) {
		return 0
	}
	for _, kv := range f.spec.Env {
		if k, v, _ := strings.Cut(kv, "="); k == "NODE_OPTIONS" && debugging(strings.Fields(v)) {
			return 0
		}
	}
	init := f.m.opts.InitTimeout
	if init <= 0 {
		init = defaultInitTimeout
	}
	return init + f.spec.Timeout
}

func (f *function) spawnLocked() error {
	if !f.handlerExists() {
		hint := ""
		if f.m.opts.BuildCommand != "" {
			hint = " (" + f.m.opts.BuildCommand + ")"
		}
		return fmt.Errorf("%s is missing; build the functions first%s", f.handlerFile(".js"), hint)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	f.nextID++
	w := &worker{
		fn:      f,
		id:      f.nextID,
		ln:      ln,
		version: f.m.version.Load(),
		recycle: make(chan struct{}),
		exited:  make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /2018-06-01/runtime/invocation/next", w.handleNext)
	mux.HandleFunc("POST /2018-06-01/runtime/invocation/{id}/response", w.handleResponse)
	mux.HandleFunc("POST /2018-06-01/runtime/invocation/{id}/error", w.handleError)
	mux.HandleFunc("POST /2018-06-01/runtime/init/error", w.handleInitError)
	w.srv = &http.Server{Handler: mux}
	go func() { _ = w.srv.Serve(ln) }()

	args := append(append([]string{}, f.m.opts.NodeArgs...), f.m.bootstrap)
	cmd := exec.Command(f.m.opts.Node, args...)
	cmd.Dir = f.spec.TaskRoot
	cmd.Env = append(append([]string{}, f.spec.Env...),
		"AWS_LAMBDA_RUNTIME_API="+ln.Addr().String(),
		"_HANDLER="+f.spec.Handler,
		"LAMBDA_TASK_ROOT="+f.spec.TaskRoot,
		"AWS_LAMBDA_FUNCTION_NAME="+f.spec.Name,
		"AWS_LAMBDA_FUNCTION_VERSION=$LATEST",
		"AWS_LAMBDA_FUNCTION_MEMORY_SIZE="+strconv.Itoa(f.spec.MemoryMB),
		"AWS_LAMBDA_INITIALIZATION_TYPE=on-demand",
		"LAMBDA_RUNTIME_DIR="+filepath.Dir(f.m.bootstrap),
		"AWS_LAMBDA_LOG_GROUP_NAME=/aws/lambda/"+f.spec.Name,
		"AWS_LAMBDA_LOG_STREAM_NAME=localaws/"+strconv.Itoa(w.id),
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		ln.Close()
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		ln.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		ln.Close()
		return err
	}
	w.cmd = cmd
	if d := f.initTimeout(); d > 0 {
		w.mu.Lock()
		w.initTimer = time.AfterFunc(d, func() { w.initTimedOut(d) })
		w.mu.Unlock()
	}
	f.workers[w] = struct{}{}
	f.starting++
	w.pumps.Add(2)
	go w.pump(stdout)
	go w.pump(stderr)
	go w.wait()
	logx.Printf(f.spec.Name, "cold start (environment %d, pid %d)", w.id, cmd.Process.Pid)
	return nil
}

func (f *function) handlerFile(extension string) string {
	module := f.spec.Handler
	if i := strings.LastIndex(module, "."); i >= 0 {
		module = module[:i]
	}
	return filepath.Join(f.spec.TaskRoot, module+extension)
}

// handlerExists reports whether the handler's module is built, with any of
// the extensions the runtime loads.
func (f *function) handlerExists() bool {
	for _, extension := range []string{".js", ".mjs", ".cjs"} {
		if info, err := os.Stat(f.handlerFile(extension)); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

type worker struct {
	fn         *function
	id         int
	ln         net.Listener
	srv        *http.Server
	cmd        *exec.Cmd
	version    int64
	pumps      sync.WaitGroup
	recycle    chan struct{}
	recycled   atomic.Bool
	killing    atomic.Bool
	idleSince  atomic.Int64  // UnixNano when it began waiting in /next; 0 while not waiting
	exited     chan struct{} // closed by wait once the process is gone
	mu         sync.Mutex
	current    *invocation
	ready      bool
	initFailed bool
	gone       bool // set with exited, under mu
	initTimer  *time.Timer
}

func (w *worker) signalRecycle() {
	if w.recycled.CompareAndSwap(false, true) {
		close(w.recycle)
	}
}

func (w *worker) kill() {
	if !w.killing.CompareAndSwap(false, true) {
		return
	}
	select {
	case <-w.exited:
		return // already reaped; its PID may belong to another process now
	default:
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = syscall.Kill(-w.cmd.Process.Pid, syscall.SIGKILL)
	}
}

// initTimedOut fails the event waiting on a worker stuck in INIT (a module
// that never finishes loading) and kills it, as Lambda does once INIT and its
// retry within the invocation have both run out.
func (w *worker) initTimedOut(after time.Duration) {
	w.mu.Lock()
	stuck := !w.ready && !w.gone
	w.mu.Unlock()
	if !stuck {
		return
	}
	f := w.fn
	logx.Errorf(f.spec.Name, "INIT did not finish within %s (Lambda allows 10s, then retries INIT within the invocation's %s timeout)", after.Round(time.Millisecond), f.spec.Timeout)
	w.kill()
	select {
	case inv := <-f.queue:
		inv.finish(errorResult("Sandbox.Timedout", fmt.Sprintf("RequestId: %s Error: Task timed out after %.2f seconds", inv.id, f.spec.Timeout.Seconds())))
	default:
	}
}

// freeze stops (or resumes) the environment's processes while it waits for
// an event, as Lambda does.
func (w *worker) freeze(stop bool) {
	if w.fn.m.opts.NoFreeze || w.cmd == nil || w.cmd.Process == nil {
		return
	}
	select {
	case <-w.exited:
		return
	default:
	}
	signal := syscall.SIGCONT
	if stop {
		signal = syscall.SIGSTOP
	}
	_ = syscall.Kill(-w.cmd.Process.Pid, signal)
}

func (w *worker) handleNext(rw http.ResponseWriter, r *http.Request) {
	f := w.fn
	w.mu.Lock()
	if w.gone {
		// A request still in flight when the process exited; wait() has
		// already settled the worker's accounting.
		w.mu.Unlock()
		http.Error(rw, `{"errorMessage":"the environment has exited","errorType":"Runtime.ExitError"}`, http.StatusGone)
		return
	}
	firstCall := !w.ready
	w.ready = true
	if firstCall && w.initTimer != nil {
		w.initTimer.Stop()
	}
	previous := w.current
	w.current = nil
	w.mu.Unlock()
	if firstCall {
		f.mu.Lock()
		f.starting--
		f.mu.Unlock()
	}
	if previous != nil {
		previous.finish(errorResult("Runtime.InvalidResponse", "the runtime asked for the next event without answering the previous one"))
	}
	if w.version != f.m.version.Load() || w.recycled.Load() {
		w.kill()
		return
	}

	f.idle.Add(1)
	var inv *invocation
	select {
	case inv = <-f.queue:
	default:
		w.idleSince.Store(time.Now().UnixNano())
		w.freeze(true)
		select {
		case inv = <-f.queue:
		case <-w.recycle:
		case <-w.exited:
		case <-r.Context().Done():
		}
		w.idleSince.Store(0)
		w.freeze(false)
	}
	f.idle.Add(-1)
	if inv == nil {
		w.kill()
		return
	}
	if f.m.closed.Load() {
		// Taken from the queue as Shutdown killed this worker.
		inv.finish(shutdownResult())
		return
	}

	timeout := f.spec.Timeout
	w.mu.Lock()
	if w.gone {
		// The process exited while this request waited: wait() has run and
		// would never settle an invocation handed to it now.
		w.mu.Unlock()
		f.requeue(inv)
		return
	}
	inv.start(timeout, func() {
		res := errorResult("Sandbox.Timedout", fmt.Sprintf("RequestId: %s Error: Task timed out after %.2f seconds", inv.id, timeout.Seconds()))
		if inv.finish(res) {
			w.kill()
		}
	})
	w.current = inv
	w.mu.Unlock()

	h := rw.Header()
	h.Set("Lambda-Runtime-Aws-Request-Id", inv.id)
	h.Set("Lambda-Runtime-Deadline-Ms", strconv.FormatInt(time.Now().Add(timeout).UnixMilli(), 10))
	h.Set("Lambda-Runtime-Invoked-Function-Arn", f.m.ARN(f.spec.Name))
	h.Set("Lambda-Runtime-Trace-Id", "Root=1-"+strconv.FormatInt(time.Now().Unix(), 16)+"-"+strings.ReplaceAll(inv.id, "-", "")[:24]+";Sampled=0")
	h.Set("Content-Type", "application/json")
	rw.WriteHeader(http.StatusOK)
	_, _ = rw.Write(inv.payload)
}

func (w *worker) take(id string) *invocation {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.current == nil || w.current.id != id {
		return nil
	}
	inv := w.current
	return inv
}

func (w *worker) handleResponse(rw http.ResponseWriter, r *http.Request) {
	inv := w.take(r.PathValue("id"))
	body, _ := io.ReadAll(io.LimitReader(r.Body, MaxSyncPayloadBytes+1))
	if inv == nil {
		http.Error(rw, `{"errorMessage":"unknown request id","errorType":"InvalidRequestID"}`, http.StatusBadRequest)
		return
	}
	if len(body) > MaxSyncPayloadBytes {
		w.awaitLogs(inv)
		inv.finish(errorResult("Function.ResponseSizeTooLarge", "Response payload size exceeded maximum allowed payload size (6291556 bytes)."))
	} else {
		w.awaitLogs(inv)
		inv.finish(&Result{Payload: body})
	}
	rw.WriteHeader(http.StatusAccepted)
	_, _ = rw.Write([]byte(`{"status":"OK"}`))
}

func (w *worker) handleError(rw http.ResponseWriter, r *http.Request) {
	inv := w.take(r.PathValue("id"))
	body, _ := io.ReadAll(io.LimitReader(r.Body, MaxSyncPayloadBytes))
	if inv == nil {
		http.Error(rw, `{"errorMessage":"unknown request id","errorType":"InvalidRequestID"}`, http.StatusBadRequest)
		return
	}
	w.awaitLogs(inv)
	inv.finish(functionError(body, r.Header.Get("Lambda-Runtime-Function-Error-Type")))
	rw.WriteHeader(http.StatusAccepted)
	_, _ = rw.Write([]byte(`{"status":"OK"}`))
}

func (w *worker) handleInitError(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, MaxSyncPayloadBytes))
	w.mu.Lock()
	w.initFailed = true
	w.mu.Unlock()
	res := functionError(body, r.Header.Get("Lambda-Runtime-Function-Error-Type"))
	logx.Errorf(w.fn.spec.Name, "INIT failed: %s %s", res.ErrorType, res.ErrorMessage)
	// The invocation that caused this cold start fails with the init error,
	// as in Lambda; the next one gets a fresh environment.
	select {
	case inv := <-w.fn.queue:
		inv.finish(res)
	default:
	}
	rw.WriteHeader(http.StatusAccepted)
	_, _ = rw.Write([]byte(`{"status":"OK"}`))
}

// logMark starts the line bootstrap.cjs writes to stdout and stderr, followed
// by the request id, before it answers an invocation. The answer and the
// handler's log lines arrive on different connections, so without it the
// answer can overtake log lines still in the pipes.
const logMark = "\x1elocalaws:logged "

// logWait bounds the wait for the mark, should the handler have closed or
// replaced stdout.
const logWait = time.Second

// awaitLogs waits until both pumps have read up to the runtime's mark for inv,
// so its logs are complete when finish takes them.
func (w *worker) awaitLogs(inv *invocation) {
	select {
	case <-inv.logged:
	case <-w.exited:
	case <-time.After(logWait):
	}
}

// maxLogLineBytes is what a log line keeps; Lambda truncates log events at
// 256 KB.
const maxLogLineBytes = 256 * 1024

func (w *worker) pump(r io.Reader) {
	defer w.pumps.Done()
	reader := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := readLine(reader, maxLogLineBytes)
		if err != nil {
			return
		}
		w.mu.Lock()
		inv := w.current
		w.mu.Unlock()
		if id, ok := strings.CutPrefix(line, logMark); ok {
			if inv != nil && inv.id == id {
				inv.markLogged()
			}
			continue
		}
		if inv != nil {
			inv.appendLog(line)
		}
		logx.Line(w.fn.spec.Name, line)
	}
}

// readLine reads one line of any length, keeping its first max bytes, so a
// huge line can't stop the pump (and with it the process, blocked writing to
// a full pipe). A final line without a newline still counts.
func readLine(r *bufio.Reader, max int) (string, error) {
	var kept []byte
	total := 0
	for {
		chunk, err := r.ReadSlice('\n')
		total += len(chunk)
		if room := max - len(kept); room > 0 {
			kept = append(kept, chunk[:min(room, len(chunk))]...)
		}
		switch {
		case err == bufio.ErrBufferFull:
			continue
		case err != nil && total == 0:
			return "", err
		}
		if err == nil {
			total-- // the newline
		}
		line := strings.TrimRight(string(kept), "\r\n")
		if total > max {
			line += fmt.Sprintf("… (%d bytes)", total)
		}
		return line, nil
	}
}

func (w *worker) wait() {
	w.pumps.Wait()
	err := w.cmd.Wait()
	_ = w.srv.Close()
	f := w.fn

	w.mu.Lock()
	current, ready, initFailed := w.current, w.ready, w.initFailed
	w.current = nil
	w.gone = true
	close(w.exited)
	if w.initTimer != nil {
		w.initTimer.Stop()
	}
	w.mu.Unlock()

	f.mu.Lock()
	delete(f.workers, w)
	if !ready {
		f.starting--
	}
	f.mu.Unlock()

	// Lambda's wording for a runtime that exits.
	reason := "Runtime exited without providing a reason"
	if err != nil {
		reason = "Runtime exited with error: " + err.Error()
	}
	switch {
	case current != nil:
		current.finish(errorResult("Runtime.ExitError", "RequestId: "+current.id+" Error: "+reason))
	case !ready && !initFailed && !w.killing.Load():
		// Died before asking for work (bad node flag, syntax error in the
		// bootstrap): fail the waiting event rather than respawn forever.
		select {
		case inv := <-f.queue:
			inv.finish(errorResult("Runtime.ExitError", "the Node runtime exited before it was ready ("+reason+"); see the log lines above"))
		default:
		}
	}
	if !w.killing.Load() && !initFailed {
		logx.Warnf(f.spec.Name, "environment %d: %s", w.id, reason)
	}
	f.ensureWorkers()
}

func functionError(body []byte, headerType string) *Result {
	var payload struct {
		ErrorType    string `json:"errorType"`
		ErrorMessage string `json:"errorMessage"`
	}
	_ = json.Unmarshal(body, &payload)
	errorType := payload.ErrorType
	if errorType == "" {
		errorType = headerType
	}
	if errorType == "" {
		errorType = "Error"
	}
	return &Result{Payload: body, FunctionError: "Unhandled", ErrorType: errorType, ErrorMessage: payload.ErrorMessage}
}

func errorResult(errorType, message string) *Result {
	body, _ := json.Marshal(map[string]any{"errorType": errorType, "errorMessage": message})
	return &Result{Payload: body, FunctionError: "Unhandled", ErrorType: errorType, ErrorMessage: message}
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// EnvValue returns a variable from a function's environment.
func (m *Manager) EnvValue(name, key string) (string, bool) {
	spec, ok := m.Spec(name)
	if !ok {
		return "", false
	}
	for _, kv := range spec.Env {
		if k, v, found := strings.Cut(kv, "="); found && k == key {
			return v, true
		}
	}
	return "", false
}
