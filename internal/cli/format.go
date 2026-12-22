//go:build unix

package cli

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gogol-ai/gogol/internal/rundir"
	"github.com/gogol-ai/gogol/internal/runmodel"
)

func fmtTime(t time.Time) string { return t.Local().Format("2006-01-02 15:04:05") }

// now is the clock status reads "today" from; tests replace it.
var now = time.Now

// fmtWhen shows a time in the local zone of now, without the date when it
// is today: "16:00:30", else "2026-12-12 09:00:00".
func fmtWhen(t time.Time) string {
	n := now()
	t = t.In(n.Location())
	if y, m, d := t.Date(); y == n.Year() && m == n.Month() && d == n.Day() {
		return t.Format("15:04:05")
	}
	return t.Format("2006-01-02 15:04:05")
}

// fmtWait shows a duration of a rate-limit wait without trailing zero
// seconds: "1h0m", "2h0m30s", "6h0m".
func fmtWait(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	return s
}

func runStatusLabel(stateDir string, r runmodel.RunRecord) string {
	if r.Status == runmodel.RunRunning && !rundir.IsOwned(stateDir, r.ID) {
		return "running (no orchestrator; use resume)"
	}
	return string(r.Status)
}

// money formats USD without a currency sign, in cents, or finer under one.
func money(v float64) string { return strings.ReplaceAll(fmtUSD(v), "$", "") }

// countNoun is "1 assumption", "2 assumptions".
func countNoun(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// fmtUSD formats a cost in dollars and cents; amounts under a cent keep
// enough digits to be told apart from zero (a short run on a small model
// costs a tenth of a cent).
func fmtUSD(v float64) string {
	switch {
	case v == 0 || v >= 0.01:
		return fmt.Sprintf("$%.2f", v)
	case v >= 0.0001:
		return strings.TrimRight(fmt.Sprintf("$%.4f", v), "0")
	}
	return "< $0.0001"
}

// printable escapes control characters in text an agent or its CLI
// produced (a verdict reason, an error, a denied command), so that it
// cannot drive the operator's terminal (escape sequences that rewrite
// lines or set the clipboard).
func printable(s string) string {
	if !strings.ContainsFunc(s, isControl) {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if isControl(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isControl(r rune) bool {
	return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Bidi_Control, r)
}

func joinDetail(detail, more string) string {
	if detail == "" {
		return more
	}
	return detail + "; " + more
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// short12 is a hash or commit shortened for status.
func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
