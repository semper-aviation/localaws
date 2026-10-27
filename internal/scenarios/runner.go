package scenarios

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/lambda"
)

// Invoker runs functions (lambda.Manager).
type Invoker interface {
	Invoke(ctx context.Context, name string, payload []byte, source string) (*lambda.Result, error)
	InvokeAsync(name string, payload []byte, source string, onDone func(*lambda.Result)) error
}

// QueueSender puts a message on a local queue, as POST /api/sqs/send does.
type QueueSender interface {
	SendMessage(queue, body, groupID, dedupID string) (messageID string, err error)
}

// WebhookSender signs and sends a provider webhook to its local function.
// The request and the answer are the webhook sender's own JSON, so a
// scenario can use whatever it accepts.
type WebhookSender interface {
	SendWebhook(ctx context.Context, request json.RawMessage) (json.RawMessage, error)
}

// HistoryLister lists recorded invocations, newest first (lambda.History).
type HistoryLister interface {
	List(function string, limit int, withLogs bool) []lambda.Record
}

// Deps are the parts of localaws a run uses.
type Deps struct {
	DB       DB
	Lambda   Invoker
	Queues   QueueSender
	Webhooks WebhookSender
	History  HistoryLister
	// BaseURL is localaws's own URL, which an http step's path is relative to.
	BaseURL string
	// HTTPClient sends http steps; it must not follow redirects off this
	// machine (New's default refuses them).
	HTTPClient *http.Client
}

// Run statuses, and step statuses.
const (
	StatusRunning   = "running"
	StatusSucceeded = "succeeded"
	StatusFailed    = "failed"
	StatusCanceled  = "canceled"

	StepPending = "pending"
	StepRunning = "running"
	StepOK      = "ok"
	StepFailed  = "failed"
	StepSkipped = "skipped"
)

// Run is one run of a scenario, as the API reports it.
type Run struct {
	ID          string            `json:"id"`
	Scenario    string            `json:"scenario"`
	Title       string            `json:"title,omitempty"`
	Params      map[string]string `json:"params"`
	DryRun      bool              `json:"dryRun"`
	Status      string            `json:"status"`
	Error       string            `json:"error,omitempty"`
	StartedAt   time.Time         `json:"startedAt"`
	FinishedAt  time.Time         `json:"finishedAt,omitzero"`
	Steps       []StepResult      `json:"steps"`
	Invocations []Invocation      `json:"invocations"`
}

// StepResult is what one step did.
type StepResult struct {
	Index      int       `json:"index"`
	ID         string    `json:"id,omitempty"`
	Kind       string    `json:"kind"`
	Title      string    `json:"title"`
	Status     string    `json:"status"`
	Summary    string    `json:"summary,omitempty"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	DurationMS int64     `json:"durationMs"`
	Output     any       `json:"output,omitempty"`
}

// Invocation is a function invocation made while a run went on; Step is the
// step that made it directly (an invoke, or a trigger fired by its SQL),
// or -1 for one it led to further along (an SQS consumer, say).
type Invocation struct {
	ID         string    `json:"id"`
	Function   string    `json:"function"`
	Source     string    `json:"source"`
	Status     string    `json:"status"`
	ErrorType  string    `json:"errorType,omitempty"`
	Enqueued   time.Time `json:"enqueued"`
	DurationMS int64     `json:"durationMs"`
	Step       int       `json:"step"`
}

// invocationGrace is how long after a run invocations still count as its:
// what a trigger or a message starts runs after the step that caused it.
const invocationGrace = 30 * time.Second

// maxRuns is how many runs the history keeps.
const maxRuns = 50

// Runner starts runs and keeps their history (in memory).
type Runner struct {
	deps Deps
	set  Set

	mu   sync.Mutex
	runs []*run // oldest first
}

type run struct {
	Run
	cancel context.CancelFunc
	done   chan struct{}
}

// New returns a Runner for set.
func New(set Set, deps Deps) *Runner {
	if deps.HTTPClient == nil {
		deps.HTTPClient = &http.Client{
			Timeout: 2 * time.Minute,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				if !localHost(req.URL.Hostname(), deps.BaseURL) {
					return fmt.Errorf("refusing a redirect to %s: not this machine", req.URL.Host)
				}
				if len(via) >= 10 {
					return errors.New("stopped after 10 redirects")
				}
				return nil
			},
		}
	}
	return &Runner{deps: deps, set: set}
}

// Scenarios are the configured scenarios, in config order.
func (r *Runner) Scenarios() Set { return r.set }

// Choices runs a parameter's choices query.
func (r *Runner) Choices(ctx context.Context, p Param) ([]Choice, error) {
	return r.deps.DB.choices(ctx, p.Query)
}

// ErrUnknownScenario is a name the config does not define.
var ErrUnknownScenario = errors.New("no such scenario")

// ErrUnknownRun is a run the history does not have.
var ErrUnknownRun = errors.New("no such run")

// Start checks the parameters and starts a run in the background.
func (r *Runner) Start(name string, given map[string]string, dryRun bool) (Run, error) {
	sc, ok := r.set.Find(name)
	if !ok {
		return Run{}, fmt.Errorf("%w %q", ErrUnknownScenario, name)
	}
	params, err := resolveParams(sc, given)
	if err != nil {
		return Run{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	rn := &run{
		Run: Run{
			ID: newID(), Scenario: sc.Name, Title: sc.Title, Params: params, DryRun: dryRun,
			Status: StatusRunning, StartedAt: time.Now(),
		},
		cancel: cancel,
		done:   make(chan struct{}),
	}
	for i, step := range sc.Steps {
		rn.Steps = append(rn.Steps, StepResult{Index: i, ID: step.ID, Kind: step.Kind(), Title: step.Summary(), Status: StepPending})
	}
	r.mu.Lock()
	r.runs = append(r.runs, rn)
	if len(r.runs) > maxRuns {
		r.runs = slices.Delete(r.runs, 0, len(r.runs)-maxRuns)
	}
	snapshot := r.snapshotLocked(rn)
	r.mu.Unlock()
	go r.execute(ctx, sc, rn)
	return snapshot, nil
}

// resolveParams fills defaults and refuses a missing required parameter, an
// unknown one, or a value its fixed choices do not offer.
func resolveParams(sc Scenario, given map[string]string) (map[string]string, error) {
	for name := range given {
		if _, ok := sc.Params.Find(name); !ok {
			var names []string
			for _, p := range sc.Params {
				names = append(names, p.Name)
			}
			if len(names) == 0 {
				return nil, fmt.Errorf("%s takes no parameters, so not %q", sc.Name, name)
			}
			return nil, fmt.Errorf("%s has no parameter %q (it has %s)", sc.Name, name, strings.Join(names, ", "))
		}
	}
	params := make(map[string]string, len(sc.Params))
	for _, p := range sc.Params {
		v, ok := given[p.Name]
		if !ok || v == "" {
			v = string(p.Default)
		}
		if v == "" && p.Required {
			return nil, fmt.Errorf("%s needs %s", sc.Name, paramLabel(p))
		}
		if v != "" && len(p.Choices) > 0 && p.Query == "" && !hasChoice(p.Choices, v) {
			values := make([]string, len(p.Choices))
			for i, c := range p.Choices {
				values[i] = c.Value
			}
			return nil, fmt.Errorf("%s: %q is not one of %s", paramLabel(p), v, strings.Join(values, ", "))
		}
		params[p.Name] = v
	}
	return params, nil
}

func paramLabel(p Param) string {
	if p.Label != "" {
		return p.Name + " (" + p.Label + ")"
	}
	return p.Name
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Runs lists the newest runs first, of one scenario or of all ("").
func (r *Runner) Runs(scenario string, limit int) []Run {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Run{}
	for i := len(r.runs) - 1; i >= 0; i-- {
		if scenario != "" && r.runs[i].Scenario != scenario {
			continue
		}
		out = append(out, r.snapshotLocked(r.runs[i]))
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

// Get returns one run with the invocations made while it went on.
func (r *Runner) Get(id string) (Run, bool) {
	r.mu.Lock()
	var found *run
	for _, rn := range r.runs {
		if rn.ID == id {
			found = rn
		}
	}
	if found == nil {
		r.mu.Unlock()
		return Run{}, false
	}
	snapshot := r.snapshotLocked(found)
	r.mu.Unlock()
	snapshot.Invocations = r.invocations(snapshot)
	return snapshot, true
}

// Wait blocks until the run has finished or ctx is done.
func (r *Runner) Wait(ctx context.Context, id string) (Run, error) {
	r.mu.Lock()
	var done chan struct{}
	for _, rn := range r.runs {
		if rn.ID == id {
			done = rn.done
		}
	}
	r.mu.Unlock()
	if done == nil {
		return Run{}, ErrUnknownRun
	}
	select {
	case <-done:
	case <-ctx.Done():
		return Run{}, ctx.Err()
	}
	got, _ := r.Get(id)
	return got, nil
}

// Cancel stops a run; the step in progress is interrupted.
func (r *Runner) Cancel(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rn := range r.runs {
		if rn.ID == id {
			rn.cancel()
			return nil
		}
	}
	return ErrUnknownRun
}

// snapshotLocked copies a run for a caller; outputs are never changed once
// set, so they are shared. r.mu must be held.
func (r *Runner) snapshotLocked(rn *run) Run {
	out := rn.Run
	out.Params = make(map[string]string, len(rn.Params))
	for k, v := range rn.Params {
		out.Params[k] = v
	}
	out.Steps = slices.Clone(rn.Steps)
	out.Invocations = []Invocation{}
	return out
}

// invocations are the recorded invocations enqueued from the run's start to
// a little after its end, oldest first, each tied to the step that made it
// when the source says so.
func (r *Runner) invocations(rn Run) []Invocation {
	out := []Invocation{}
	if r.deps.History == nil {
		return out
	}
	until := time.Now()
	if !rn.FinishedAt.IsZero() && rn.FinishedAt.Add(invocationGrace).Before(until) {
		until = rn.FinishedAt.Add(invocationGrace)
	}
	bySource := map[string]int{}
	for _, step := range rn.Steps {
		if step.Kind == KindInvoke {
			bySource[invokeSource(rn.ID, step.Index)] = step.Index
		}
		if o, ok := step.Output.(map[string]any); ok {
			list, _ := o["triggered"].([]any)
			for _, t := range list {
				if t, ok := t.(map[string]any); ok {
					bySource[triggerSource(stringify(t["id"]))] = step.Index
				}
			}
		}
	}
	for _, rec := range r.deps.History.List("", 500, false) {
		if rec.Enqueued.Before(rn.StartedAt) || rec.Enqueued.After(until) {
			continue
		}
		step := -1
		source, _, _ := strings.Cut(rec.Source, ", retry ")
		if i, ok := bySource[source]; ok {
			step = i
		}
		out = append(out, Invocation{
			ID: rec.ID, Function: rec.Function, Source: rec.Source, Status: rec.Status, ErrorType: rec.ErrorType,
			Enqueued: rec.Enqueued, DurationMS: rec.DurationMS, Step: step,
		})
	}
	slices.Reverse(out)
	return out
}

func invokeSource(runID string, step int) string {
	return fmt.Sprintf("scenario run %s step %d", runID[:8], step)
}

// triggerSource is how the bridge labels an invocation a trigger recorded.
func triggerSource(id string) string {
	return "postgres trigger (localaws.lambda_invocations #" + id + ")"
}

// update changes a run under the lock snapshots are taken with.
func (r *Runner) update(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f()
}

func (r *Runner) execute(ctx context.Context, sc Scenario, rn *run) {
	defer close(rn.done)
	defer rn.cancel()
	scope := &scope{params: rn.Params, steps: make([]stepValue, len(sc.Steps)), ids: map[string]int{}}
	for i, step := range sc.Steps {
		if step.ID != "" {
			scope.ids[step.ID] = i
		}
	}
	status, failure := StatusSucceeded, ""
	for i, step := range sc.Steps {
		if ctx.Err() != nil {
			status = StatusCanceled
			break
		}
		if rn.DryRun && step.Kind() != KindSQL {
			r.update(func() {
				rn.Steps[i].Status = StepSkipped
				rn.Steps[i].Summary = "skipped: a dry run runs only SQL"
			})
			scope.steps[i] = stepValue{done: true, skipped: true}
			continue
		}
		started := time.Now()
		r.update(func() {
			rn.Steps[i].Status = StepRunning
			rn.Steps[i].StartedAt = started
		})
		output, summary, err := r.runStep(ctx, rn, i, step, scope)
		normalized := normalize(output)
		scope.steps[i] = stepValue{output: normalized, done: true}
		r.update(func() {
			s := &rn.Steps[i]
			s.DurationMS = time.Since(started).Milliseconds()
			s.Output = normalized
			s.Summary = summary
			s.Status = StepOK
			if err != nil {
				s.Status = StepFailed
				s.Error = err.Error()
			}
		})
		if err != nil {
			status, failure = StatusFailed, fmt.Sprintf("step %d (%s): %v", i, step.Summary(), err)
			if ctx.Err() != nil {
				status, failure = StatusCanceled, ""
			}
			break
		}
	}
	r.update(func() {
		rn.Status, rn.Error, rn.FinishedAt = status, failure, time.Now()
		if status == StatusCanceled {
			rn.Error = "canceled"
		}
		for i := range rn.Steps {
			if rn.Steps[i].Status == StepPending {
				rn.Steps[i].Status = StepSkipped
				rn.Steps[i].Summary = "not run: the run " + status + " before it"
			}
		}
	})
}

// normalize turns an output into plain JSON values (maps, lists, strings,
// json.Number, booleans), which is what templates walk.
func normalize(v any) any {
	if v == nil {
		return nil
	}
	var out any
	if err := unmarshalNumbers(marshal(v), &out); err != nil {
		return nil
	}
	return out
}

func (r *Runner) runStep(ctx context.Context, rn *run, index int, step Step, sc *scope) (any, string, error) {
	switch step.Kind() {
	case KindSQL:
		return r.sqlStep(ctx, rn, step, sc)
	case KindInvoke:
		return r.invokeStep(ctx, rn, index, step, sc)
	case KindSQS:
		return r.sqsStep(step, sc)
	case KindWebhook:
		return r.webhookStep(ctx, step, sc)
	case KindHTTP:
		return r.httpStep(ctx, step, sc)
	case KindWait:
		return r.waitStep(ctx, rn, step, sc)
	}
	return nil, "", errors.New("unknown step kind")
}

func (r *Runner) bindAll(texts []string, sc *scope) ([]boundStatement, error) {
	out := make([]boundStatement, 0, len(texts))
	for _, text := range texts {
		st, err := scanSQL(text)
		if err != nil {
			return nil, err
		}
		sql, args, err := st.bind(sc)
		if err != nil {
			return nil, err
		}
		out = append(out, boundStatement{sql: sql, args: args})
	}
	return out, nil
}

func (r *Runner) sqlStep(ctx context.Context, rn *run, step Step, sc *scope) (any, string, error) {
	statements, err := r.bindAll(step.SQL, sc)
	if err != nil {
		return nil, "", err
	}
	out, err := r.deps.DB.execSQL(ctx, "localaws scenario "+rn.Scenario, statements, rn.DryRun)
	if err != nil {
		return out, "", err
	}
	summary := plural(int(out.RowsAffected), "row") + " affected"
	if len(out.Rows) > 0 {
		summary = plural(len(out.Rows), "row") + " returned, " + plural(int(out.RowsAffected), "row") + " affected"
	}
	if n := len(out.Triggered); n > 0 {
		summary += ", " + plural(n, "trigger invocation")
		if out.RolledBack {
			summary += " (not run)"
		}
	}
	if out.RolledBack {
		summary += "; rolled back (dry run)"
	}
	return out, summary, nil
}

type invokeOutput struct {
	Function     string `json:"function"`
	RequestID    string `json:"requestId,omitempty"`
	Queued       bool   `json:"queued,omitempty"`
	Failed       bool   `json:"failed"`
	ErrorType    string `json:"errorType,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	Response     any    `json:"response,omitempty"`
	DurationMS   int64  `json:"durationMs,omitempty"`
}

func (r *Runner) invokeStep(ctx context.Context, rn *run, index int, step Step, sc *scope) (any, string, error) {
	fn, err := sc.expandText(step.Invoke, nil)
	if err != nil {
		return nil, "", err
	}
	payload, err := sc.expandJSON(step.Payload)
	if err != nil {
		return nil, "", fmt.Errorf("payload: %w", err)
	}
	if payload == nil {
		payload = json.RawMessage("{}")
	}
	source := invokeSource(rn.ID, index)
	if step.Async {
		if err := r.deps.Lambda.InvokeAsync(fn, payload, source, nil); err != nil {
			return nil, "", err
		}
		return invokeOutput{Function: fn, Queued: true}, "queued an event for " + fn, nil
	}
	res, err := r.deps.Lambda.Invoke(ctx, fn, payload, source)
	if err != nil {
		return nil, "", err
	}
	out := invokeOutput{
		Function: fn, RequestID: res.RequestID, Failed: res.Failed(), ErrorType: res.ErrorType,
		ErrorMessage: res.ErrorMessage, Response: jsonOrText(res.Payload), DurationMS: res.Duration.Milliseconds(),
	}
	if res.Failed() {
		return out, "", fmt.Errorf("%s failed: %s: %s", fn, res.ErrorType, res.ErrorMessage)
	}
	return out, "ok, request " + res.RequestID, nil
}

func (r *Runner) sqsStep(step Step, sc *scope) (any, string, error) {
	queue, err := sc.expandText(step.SQS, nil)
	if err != nil {
		return nil, "", err
	}
	body, _, err := sc.expandBody(step.Body)
	if err != nil {
		return nil, "", fmt.Errorf("body: %w", err)
	}
	group, err := sc.expandText(step.GroupID, nil)
	if err != nil {
		return nil, "", err
	}
	dedup, err := sc.expandText(step.DedupID, nil)
	if err != nil {
		return nil, "", err
	}
	id, err := r.deps.Queues.SendMessage(queue, body, group, dedup)
	if err != nil {
		return nil, "", err
	}
	return map[string]any{"queue": queue, "messageId": id}, "sent " + id + " to " + queue, nil
}

func (r *Runner) webhookStep(ctx context.Context, step Step, sc *scope) (any, string, error) {
	req, err := sc.expandJSON(step.Webhook)
	if err != nil {
		return nil, "", err
	}
	raw, err := r.deps.Webhooks.SendWebhook(ctx, req)
	if err != nil {
		return nil, "", err
	}
	// One webhook's answer, or an action's: its summary and each webhook it
	// sent.
	type answer struct {
		Function string `json:"function"`
		Target   string `json:"target"`
		Status   int    `json:"status"`
		Event    string `json:"event"`
	}
	var res struct {
		answer
		Summary string   `json:"summary"`
		Results []answer `json:"results"`
	}
	_ = json.Unmarshal(raw, &res)
	out := jsonOrText(raw)
	summary, sent := fmt.Sprintf("%s %s → %d", res.Function, res.Event, res.Status), []answer{res.answer}
	if res.Summary != "" {
		summary, sent = res.Summary, res.Results
	}
	for _, a := range sent {
		if a.Status >= 400 {
			return out, summary, fmt.Errorf("%s answered %d", cmp.Or(a.Function, a.Target), a.Status)
		}
	}
	return out, summary, nil
}

type httpOutput struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    any               `json:"body"`
}

// maxHTTPBody is how much of an http step's answer is kept.
const maxHTTPBody = 256 << 10

func (r *Runner) httpStep(ctx context.Context, step Step, sc *scope) (any, string, error) {
	raw, err := sc.expandText(step.URL, urlComponent)
	if err != nil {
		return nil, "", err
	}
	u, err := checkLocalURL(raw, r.deps.BaseURL)
	if err != nil {
		return nil, "", err
	}
	body, isJSON, err := sc.expandBody(step.Body)
	if err != nil {
		return nil, "", fmt.Errorf("body: %w", err)
	}
	var reader io.Reader
	if len(step.Body) > 0 {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(step.HTTP), u.String(), reader)
	if err != nil {
		return nil, "", err
	}
	if isJSON {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range step.Headers {
		v, err := sc.expandText(value, nil)
		if err != nil {
			return nil, "", fmt.Errorf("headers.%s: %w", name, err)
		}
		req.Header.Set(name, v)
	}
	res, err := r.deps.HTTPClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxHTTPBody))
	if err != nil {
		return nil, "", err
	}
	out := httpOutput{Status: res.StatusCode, Headers: map[string]string{}, Body: jsonOrText(answer)}
	for name := range res.Header {
		out.Headers[name] = res.Header.Get(name)
	}
	summary := fmt.Sprintf("%s %s → %d", req.Method, u.Redacted(), res.StatusCode)
	if res.StatusCode >= 400 {
		return out, summary, fmt.Errorf("%s answered %d", u.Redacted(), res.StatusCode)
	}
	return out, summary, nil
}

// Wait defaults.
const (
	defaultWaitTimeout  = 30 * time.Second
	defaultWaitInterval = 500 * time.Millisecond
)

func (r *Runner) waitStep(ctx context.Context, rn *run, step Step, sc *scope) (any, string, error) {
	w := step.Wait
	started := time.Now()
	if w.Until == "" {
		d := seconds(w.Seconds)
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return nil, "", ctx.Err()
		}
		return map[string]any{"waitedMs": time.Since(started).Milliseconds()}, "waited " + d.String(), nil
	}
	statements, err := r.bindAll([]string{w.Until}, sc)
	if err != nil {
		return nil, "", err
	}
	timeout, interval := defaultWaitTimeout, defaultWaitInterval
	if w.TimeoutSeconds > 0 {
		timeout = seconds(w.TimeoutSeconds)
	}
	if w.IntervalSeconds > 0 {
		interval = seconds(w.IntervalSeconds)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := r.deps.DB.connect(ctx, "localaws scenario "+rn.Scenario)
	if err != nil {
		return nil, "", err
	}
	defer conn.Close(context.Background())
	for attempt := 1; ; attempt++ {
		ok, row, err := holds(ctx, conn, statements[0])
		if err != nil && ctx.Err() == nil {
			return nil, "", err
		}
		waited := time.Since(started)
		if ok {
			out := map[string]any{"waitedMs": waited.Milliseconds(), "attempts": attempt, "row": row}
			return out, fmt.Sprintf("held after %s", waited.Round(time.Millisecond)), nil
		}
		select {
		case <-time.After(interval):
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return map[string]any{"waitedMs": waited.Milliseconds(), "attempts": attempt},
					"", fmt.Errorf("the condition did not hold within %s", timeout)
			}
			return nil, "", ctx.Err()
		}
	}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// jsonOrText is a body decoded when it is JSON, else as text.
func jsonOrText(raw []byte) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	var v any
	if unmarshalNumbers(raw, &v) == nil {
		return v
	}
	return string(raw)
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
