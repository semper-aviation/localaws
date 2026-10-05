package server

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semper-aviation/localaws/internal/intercept"
	"github.com/semper-aviation/localaws/internal/logx"
)

// Egress decisions: local (routed to localaws: the record names the fake),
// allow and warn (it reached the real network), block (it failed), and
// fallback (local S3 sent a missing key's read to its public URL).
const (
	EgressLocal    = "local"
	EgressFallback = "fallback"
)

// EgressRecord is what one process sent to one host, counted.
type EgressRecord struct {
	At       time.Time `json:"at"`
	Process  string    `json:"process,omitempty"`
	Decision string    `json:"decision"`
	Target   string    `json:"target,omitempty"`
	Host     string    `json:"host"`
	Method   string    `json:"method"`
	Path     string    `json:"path"`
	Count    int       `json:"count"`
}

// EgressHost sums up the requests to one host with one decision.
type EgressHost struct {
	Host      string    `json:"host"`
	Decision  string    `json:"decision"`
	Target    string    `json:"target,omitempty"`
	Count     int       `json:"count"`
	Last      time.Time `json:"last"`
	Method    string    `json:"method"`
	Path      string    `json:"path"`
	Processes []string  `json:"processes"`
}

// egressLog keeps the newest records and a summary per host. It is not
// saved: it describes the processes running now.
type egressLog struct {
	mu     sync.Mutex
	recent []EgressRecord
	hosts  map[string]*EgressHost
}

const egressKept = 500

func (l *egressLog) add(r EgressRecord) {
	if r.At.IsZero() {
		r.At = time.Now()
	}
	if r.Count < 1 {
		r.Count = 1
	}
	r.Host = clip(strings.ToLower(r.Host), 253)
	r.Path = clip(r.Path, 200)
	r.Process = clip(r.Process, 120)
	r.Target = clip(r.Target, 80)
	r.Method = clip(strings.ToUpper(r.Method), 16)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recent = append(l.recent, r)
	if len(l.recent) > egressKept {
		l.recent = slices.Clone(l.recent[len(l.recent)-egressKept:])
	}
	if l.hosts == nil {
		l.hosts = map[string]*EgressHost{}
	}
	key := r.Decision + " " + r.Host + " " + r.Target
	h, ok := l.hosts[key]
	if !ok {
		if len(l.hosts) >= 1000 {
			return
		}
		h = &EgressHost{Host: r.Host, Decision: r.Decision, Target: r.Target, Processes: []string{}}
		l.hosts[key] = h
	}
	h.Count += r.Count
	h.Last, h.Method, h.Path = r.At, r.Method, r.Path
	if r.Process != "" && !slices.Contains(h.Processes, r.Process) && len(h.Processes) < 10 {
		h.Processes = append(h.Processes, r.Process)
	}
}

// Hosts is every host, the most recent first.
func (l *egressLog) Hosts() []EgressHost {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]EgressHost, 0, len(l.hosts))
	for _, h := range l.hosts {
		c := *h
		c.Processes = slices.Clone(h.Processes)
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Last.Equal(out[j].Last) {
			return out[i].Last.After(out[j].Last)
		}
		return out[i].Host < out[j].Host
	})
	return out
}

// Recent is the newest records first.
func (l *egressLog) Recent(limit int) []EgressRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]EgressRecord, 0, min(limit, len(l.recent)))
	for i := len(l.recent) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, l.recent[i])
	}
	return out
}

func (l *egressLog) Reset() {
	l.mu.Lock()
	l.recent, l.hosts = nil, nil
	l.mu.Unlock()
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// noteIntercepted records a request the preload routed here and takes off
// the headers it added, so nothing passes them on (a replay upstream).
func (s *Server) noteIntercepted(r *http.Request, route string) bool {
	host := r.Header.Get(intercept.HeaderOriginalHost)
	if host == "" {
		return false
	}
	target := r.Header.Get(intercept.HeaderTarget)
	if target == "" {
		target = route
	}
	s.egress.add(EgressRecord{Decision: EgressLocal, Target: target, Host: host, Method: r.Method, Path: r.URL.Path, Process: r.Header.Get(intercept.HeaderProcess)})
	for _, h := range []string{intercept.HeaderOriginalHost, intercept.HeaderTarget, intercept.HeaderProcess} {
		r.Header.Del(h)
	}
	return true
}

// egressReport is what the preload sends about the requests it let out or
// stopped.
type egressReport struct {
	Process string `json:"process"`
	Records []struct {
		Decision string `json:"decision"`
		Target   string `json:"target"`
		Host     string `json:"host"`
		Method   string `json:"method"`
		Path     string `json:"path"`
		Count    int    `json:"count"`
	} `json:"records"`
}

func (s *Server) serveEgress(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 || limit > egressKept {
			limit = 100
		}
		writeJSON(w, http.StatusOK, map[string]any{"hosts": s.egress.Hosts(), "recent": s.egress.Recent(limit)})
	case http.MethodPost:
		var report egressReport
		if err := decode(r, &report); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if len(report.Records) > 1000 {
			writeErr(w, http.StatusBadRequest, errors.New("at most 1000 records a report"))
			return
		}
		for _, rec := range report.Records {
			switch rec.Decision {
			case intercept.Allow, intercept.Warn, intercept.Block:
			default:
				writeErr(w, http.StatusBadRequest, errors.New("decision must be allow, warn or block"))
				return
			}
			if rec.Host == "" {
				writeErr(w, http.StatusBadRequest, errors.New("a record needs a host"))
				return
			}
		}
		for _, rec := range report.Records {
			s.egress.add(EgressRecord{Process: report.Process, Decision: rec.Decision, Target: rec.Target, Host: rec.Host, Method: rec.Method, Path: rec.Path, Count: max(rec.Count, 1)})
			if rec.Decision == intercept.Block {
				logx.Warnf("intercept", "%s: blocked %s %s%s", orDash(report.Process), rec.Method, rec.Host, rec.Path)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeErr(w, http.StatusMethodNotAllowed, errors.New("GET or POST"))
	}
	_, _ = io.Copy(io.Discard, r.Body)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// InterceptInfo is the intercept section in the status.
type InterceptInfo struct {
	Unknown  string   `json:"unknown"`
	AWS      bool     `json:"aws"`
	Hosts    []string `json:"hosts"`
	Rewrites int      `json:"rewrites"`
}

func (s *Server) interceptInfo() *InterceptInfo {
	if s.Local.Intercept == nil {
		return nil
	}
	cfg := InterceptConfig(s.Local)
	info := &InterceptInfo{Unknown: cfg.Unknown, AWS: cfg.AWS, Hosts: []string{}, Rewrites: len(cfg.Rewrite)}
	cfg.Encode() // sorts the rules as the preload tries them
	for _, rule := range cfg.Rules {
		info.Hosts = append(info.Hosts, rule.Host+rule.Path+" → "+rule.Target)
	}
	return info
}
