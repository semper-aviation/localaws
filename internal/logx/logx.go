// Package logx prints tagged, optionally coloured lines to stdout.
package logx

import (
	"fmt"
	"hash/fnv"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	mu     sync.Mutex
	colour = isTerminal()
	quiet  atomic.Bool // tests set it while workers from earlier tests still log
)

var palette = []string{"36", "32", "33", "35", "34", "96", "92", "93", "95", "94"}

// SetQuiet silences all output (used by tests).
func SetQuiet(q bool) { quiet.Store(q) }

// Printf writes one line tagged with component. Control characters in it
// are escaped, since the values often come from requests and could
// otherwise move the cursor, recolour or retitle the terminal, or forge
// lines.
func Printf(component, format string, args ...any) {
	Line(component, Escape(fmt.Sprintf(format, args...)))
}

// Escape shows control characters other than tab as \xNN.
func Escape(s string) string {
	if !strings.ContainsFunc(s, isControl) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if isControl(r) {
			fmt.Fprintf(&b, "\\x%02x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// isControl is a C0 or C1 control character or DEL; C1 includes CSI
// (U+009B), which some terminals honour like ESC [.
func isControl(r rune) bool {
	return r != '\t' && (r < 0x20 || r >= 0x7f && r < 0xa0)
}

// Line writes one pre-formatted line tagged with component. It is written
// as is: a function's own output keeps its colours.
func Line(component, line string) {
	if quiet.Load() {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	stamp := time.Now().Format("15:04:05.000")
	if colour {
		fmt.Fprintf(os.Stdout, "\x1b[2m%s\x1b[0m \x1b[%sm%-28s\x1b[0m %s\n", stamp, colourFor(component), component, line)
		return
	}
	fmt.Fprintf(os.Stdout, "%s %-28s %s\n", stamp, component, line)
}

// Warnf writes a highlighted warning.
func Warnf(component, format string, args ...any) {
	msg := Escape(fmt.Sprintf(format, args...))
	if colour {
		msg = "\x1b[33mWARNING\x1b[0m " + msg
	} else {
		msg = "WARNING " + msg
	}
	Line(component, msg)
}

// Errorf writes a highlighted error.
func Errorf(component, format string, args ...any) {
	msg := Escape(fmt.Sprintf(format, args...))
	if colour {
		msg = "\x1b[31mERROR\x1b[0m " + msg
	} else {
		msg = "ERROR " + msg
	}
	Line(component, msg)
}

func colourFor(component string) string {
	h := fnv.New32a()
	h.Write([]byte(component))
	return palette[int(h.Sum32())%len(palette)]
}

func isTerminal() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	info, err := os.Stdout.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
