package traces

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Text is a trace for a terminal: a line about the trace, its spans as an
// indented tree with offsets and durations, then each span's attributes and
// events. The CLI and the TUI both show it.
func Text(d Detail) string {
	var b strings.Builder
	name := d.Name
	if name == "" {
		name = "(unnamed)"
	}
	b.WriteString(name + "\n")
	facts := []string{"trace " + d.TraceID}
	if d.Service != "" {
		facts = append(facts, d.Service)
	}
	if d.Start != "" {
		if t, err := time.Parse(time.RFC3339Nano, d.Start); err == nil {
			facts = append(facts, t.Local().Format("2006-01-02 15:04:05.000 MST"))
		}
	}
	facts = append(facts, duration(d.DurationMs), plural(d.SpanCount, "span"))
	if d.Errors > 0 {
		facts = append(facts, plural(d.Errors, "error"))
	}
	if d.HTTPStatus != 0 {
		facts = append(facts, "HTTP "+strconv.FormatInt(d.HTTPStatus, 10))
	}
	if !d.Root {
		facts = append(facts, "no root span yet")
	}
	b.WriteString(strings.Join(facts, " · ") + "\n\n")

	tw := tabwriter.NewWriter(&b, 0, 2, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintln(tw, "START\tDURATION\t")
	for _, s := range d.Spans {
		line := strings.Repeat("  ", s.Depth) + s.Name
		if s.Status == "error" {
			line += "  ERROR"
			if s.StatusMessage != "" {
				line += ": " + s.StatusMessage
			}
		}
		fmt.Fprintf(tw, "+%s\t%s\t  %-8s %s\n", duration(s.OffsetMs), duration(s.DurationMs), s.Kind, line)
	}
	_ = tw.Flush()

	// Each distinct resource once, in the order its spans appear.
	var resources []string
	for _, s := range d.Spans {
		b.WriteString("\n── " + s.Name + " · " + s.Kind + " · " + duration(s.DurationMs) + " · span " + s.SpanID + "\n")
		if s.Scope != "" {
			b.WriteString("   scope " + strings.TrimSpace(s.Scope+" "+s.ScopeVersion) + "\n")
		}
		writeAttrs(&b, s.Attributes, "   ")
		for _, e := range s.Events {
			offset := ""
			if e.TimeUnixNano > 0 && s.StartUnixNano > 0 {
				offset = " +" + duration(ms(e.TimeUnixNano-s.StartUnixNano))
			}
			b.WriteString("   event " + e.Name + offset + "\n")
			writeAttrs(&b, e.Attributes, "     ")
		}
		for _, l := range s.Links {
			b.WriteString("   link trace " + l.TraceID + " span " + l.SpanID + "\n")
		}
		if n := s.DroppedAttributes + s.DroppedEvents + s.DroppedLinks; n > 0 {
			b.WriteString(fmt.Sprintf("   dropped by the SDK: %d attributes, %d events, %d links\n", s.DroppedAttributes, s.DroppedEvents, s.DroppedLinks))
		}
		if key := attrsLine(s.Resource); key != "" && !slices.Contains(resources, key) {
			resources = append(resources, key)
		}
	}
	for _, key := range resources {
		b.WriteString("\nresource " + key + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeAttrs(b *strings.Builder, attrs []Attr, indent string) {
	width := 0
	for _, a := range attrs {
		width = max(width, len(a.Key))
	}
	for _, a := range attrs {
		value := Format(a)
		value = strings.ReplaceAll(value, "\n", "\n"+indent+strings.Repeat(" ", width+2))
		b.WriteString(fmt.Sprintf("%s%-*s  %s\n", indent, width, a.Key, value))
	}
}

func attrsLine(attrs []Attr) string {
	parts := make([]string, 0, len(attrs))
	for _, a := range attrs {
		parts = append(parts, a.Key+"="+Format(a))
	}
	return strings.Join(parts, " ")
}

// Format is an attribute's value as text: strings as they are, other kinds
// as JSON, bytes as base64.
func Format(a Attr) string {
	switch v := a.Value.(type) {
	case nil:
		return "(empty)"
	case string:
		if a.Type == "bytes" {
			return v + " (base64)"
		}
		return v
	case float64:
		if a.Type == "int" {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	raw, _ := json.Marshal(a.Value)
	return string(raw)
}

func duration(ms float64) string {
	switch {
	case ms >= 1000:
		return strconv.FormatFloat(ms/1000, 'f', 2, 64) + " s"
	case ms >= 10:
		return strconv.FormatFloat(ms, 'f', 1, 64) + " ms"
	}
	return strconv.FormatFloat(ms, 'f', 2, 64) + " ms"
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
