// Package ui has the small terminal helpers msgprune shares: sizes, counts, a progress line and
// a typed confirmation.
package ui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

// Size formats bytes in decimal units, like Android's Settings (1 GB = 1,000,000,000 bytes).
func Size(n int64) string {
	units := []struct {
		name string
		div  float64
	}{{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}}
	for _, u := range units {
		if float64(n) >= u.div {
			v := float64(n) / u.div
			s := strconv.FormatFloat(v, 'f', 1, 64)
			if v >= 100 {
				s = strconv.FormatFloat(v, 'f', 0, 64)
			}
			return strings.TrimSuffix(s, ".0") + " " + u.name
		}
	}
	return fmt.Sprintf("%d B", n)
}

// ParseSize reads "500KB", "5MB", "1.5GB" or plain bytes (decimal units).
func ParseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mult := 1.0
	for _, u := range []struct {
		suffix string
		mult   float64
	}{{"KIB", 1024}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12},
		{"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"B", 1}} {
		if strings.HasSuffix(t, u.suffix) {
			mult = u.mult
			t = strings.TrimSpace(strings.TrimSuffix(t, u.suffix))
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("can't understand the size %q (examples: 500KB, 5MB, 1.5GB)", s)
	}
	return int64(v * mult), nil
}

// ParseCutoff reads "90d", "12w", "6mo", "2y" (that long ago) or a date "2024-01-31".
func ParseCutoff(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t, nil
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, err := strconv.Atoi(s[:i])
	unit := strings.TrimSpace(s[i:])
	if err != nil || n <= 0 {
		return time.Time{}, fmt.Errorf("can't understand %q (examples: 90d, 12w, 6mo, 2y, 2024-01-31)", s)
	}
	switch unit {
	case "d", "day", "days":
		return now.AddDate(0, 0, -n), nil
	case "w", "wk", "week", "weeks":
		return now.AddDate(0, 0, -7*n), nil
	case "mo", "month", "months":
		return now.AddDate(0, -n, 0), nil
	case "y", "yr", "year", "years":
		return now.AddDate(-n, 0, 0), nil
	}
	return time.Time{}, fmt.Errorf("can't understand %q (examples: 90d, 12w, 6mo, 2y, 2024-01-31; use mo for months)", s)
}

// Count formats 1234567 as 1,234,567.
func Count(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + Count(-n)
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Plural gives "1 photo" / "3 photos".
func Plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return Count(n) + " " + many
}

// IsTerminal reports whether f is an interactive terminal.
func IsTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// Progress is a status line on stderr that redraws in place on a terminal and prints
// occasionally otherwise.
type Progress struct {
	mu    sync.Mutex
	out   io.Writer
	fd    int
	tty   bool
	start time.Time
	last  time.Time
	shown bool
}

func NewProgress() *Progress {
	return &Progress{out: os.Stderr, fd: int(os.Stderr.Fd()), tty: IsTerminal(os.Stderr), start: time.Now()}
}

// Fit shortens line to fit a terminal width columns wide. A redrawn status line that wraps
// leaves its first half behind on every update, so the terminal fills up with copies.
func Fit(line string, width int) string {
	r := []rune(line)
	if width < 10 || len(r) < width {
		return line
	}
	return string(r[:width-2]) + "…"
}

func (p *Progress) width() int {
	w, _, err := term.GetSize(p.fd)
	if err != nil {
		return 0
	}
	return w
}

// Update shows line (call as often as you like).
func (p *Progress) Update(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	interval := 200 * time.Millisecond
	if !p.tty {
		interval = 10 * time.Second
	}
	if p.shown && now.Sub(p.last) < interval {
		return
	}
	p.last, p.shown = now, true
	if p.tty {
		fmt.Fprintf(p.out, "\r\033[K%s", Fit(line, p.width()))
	} else {
		fmt.Fprintln(p.out, line)
	}
}

// Done prints the final line and moves to a new line.
func (p *Progress) Done(line string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tty {
		fmt.Fprintf(p.out, "\r\033[K%s\n", line)
	} else {
		fmt.Fprintln(p.out, line)
	}
}

// Clear removes the progress line (terminal only), e.g. before printing a notice.
func (p *Progress) Clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tty && p.shown {
		fmt.Fprint(p.out, "\r\033[K")
	}
}

// ETA estimates time left from progress so far.
func ETA(start time.Time, done, total int) string {
	if done <= 0 || done >= total {
		return ""
	}
	elapsed := time.Since(start)
	if elapsed < 3*time.Second {
		return ""
	}
	left := time.Duration(float64(elapsed) / float64(done) * float64(total-done))
	return ", about " + Duration(left) + " left"
}

// Duration formats a duration for people: 45s, 12 min, 1.5 h.
func Duration(d time.Duration) string {
	switch {
	case d < 90*time.Second:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < 90*time.Minute:
		return fmt.Sprintf("%d min", int(d.Minutes()+0.5))
	}
	return fmt.Sprintf("%.1f h", d.Hours())
}

// Confirm asks the person to type word exactly. Returns false on anything else or no terminal.
func Confirm(ctx context.Context, prompt, word string) bool {
	if !IsTerminal(os.Stdin) {
		fmt.Println("Refusing to continue without a terminal to confirm in; add --yes if you're sure.")
		return false
	}
	fmt.Printf("%s", prompt)
	line, err := ReadLine(ctx)
	if err != nil {
		fmt.Println()
		return false
	}
	return strings.EqualFold(strings.TrimSpace(line), word)
}

// ReadLine reads a line from the keyboard. msgprune catches Ctrl-C to stop cleanly, so a plain
// read would sit there until Enter; this one gives up as soon as ctx ends.
func ReadLine(ctx context.Context) (string, error) {
	type result struct {
		line string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		got <- result{line, err}
	}()
	select {
	case r := <-got:
		return r.line, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Home shortens a path for display: ~ for the home folder.
func Home(path string) string {
	home, err := os.UserHomeDir()
	if err == nil && home != "" && strings.HasPrefix(path, home+string(os.PathSeparator)) {
		return "~" + path[len(home):]
	}
	return path
}
