// Package ui draws aflow's terminal output: one line per step, a live status
// line for the running step, and prompts for confirmations and agent questions.
package ui

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

var (
	frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)
)

type running struct {
	indent     string
	n, total   int
	label, who string
	start      time.Time
	last       string
}

// left is the step's name column: "label  who", or just the label.
func (r *running) left() string {
	if r.who == "" {
		return r.label
	}
	return fmt.Sprintf("%-12s %s", r.label, r.who)
}

// Options configure a UI.
type Options struct {
	Interactive bool          // someone can answer prompts
	Verbose     bool          // print every line the step produces
	In          *bufio.Reader // where answers are read from; standard input when nil
}

// UI writes to stdout and reads answers from stdin.
type UI struct {
	out         io.Writer
	in          *bufio.Reader
	fd          int
	tty, color  bool
	interactive bool
	verbose     bool

	mu     sync.Mutex
	cur    *running
	paused bool
	queued []string
	frame  int

	promptMu sync.Mutex
	stop     chan struct{}
	once     sync.Once
}

// New creates the UI. On a terminal it animates a status line; otherwise it
// prints plain lines only.
func New(o Options) *UI {
	u := &UI{
		out: os.Stdout, in: o.In, fd: int(os.Stdout.Fd()),
		interactive: o.Interactive, verbose: o.Verbose, stop: make(chan struct{}),
	}
	if u.in == nil {
		u.in = bufio.NewReader(os.Stdin)
	}
	u.tty = term.IsTerminal(u.fd)
	u.color = u.tty && os.Getenv("NO_COLOR") == ""
	if u.tty {
		go u.spin()
	}
	return u
}

// Close stops the status line animation.
func (u *UI) Close() { u.once.Do(func() { close(u.stop) }) }

// Interactive reports whether prompts can be answered.
func (u *UI) Interactive() bool { return u.interactive }

func (u *UI) paint(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return "\033[" + code + "m" + s + "\033[0m"
}

func (u *UI) spin() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-u.stop:
			return
		case <-t.C:
			u.mu.Lock()
			u.frame++
			u.draw()
			u.mu.Unlock()
		}
	}
}

// draw repaints the status line. Callers hold u.mu.
func (u *UI) draw() {
	if !u.tty || u.cur == nil || u.paused {
		return
	}
	r := u.cur
	el := time.Since(r.start)
	line := fmt.Sprintf("%s%s %d/%d %-28s %6s", r.indent, frames[u.frame%len(frames)], r.n, r.total, r.left(),
		fmt.Sprintf("%d:%02d", int(el.Minutes()), int(el.Seconds())%60))
	if r.last != "" {
		line += "   " + r.last
	}
	width, _, err := term.GetSize(u.fd)
	if err != nil || width <= 0 {
		width = 80
	}
	if rs := []rune(line); len(rs) > width-1 {
		line = string(rs[:width-1])
	}
	fmt.Fprint(u.out, "\r\033[K"+line)
}

// println prints a full line above the status line. Callers hold u.mu.
func (u *UI) println(s string) {
	if u.paused {
		u.queued = append(u.queued, s)
		return
	}
	if u.tty && u.cur != nil {
		fmt.Fprint(u.out, "\r\033[K")
	}
	fmt.Fprintln(u.out, s)
}

// Line prints an ordinary line.
func (u *UI) Line(format string, a ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.println(fmt.Sprintf(format, a...))
}

// Dim prints a de-emphasised, indented line.
func (u *UI) Dim(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.println(u.paint("2", "      "+s))
}

// Event prints a control-flow notice such as a loop-back.
func (u *UI) Event(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.println(u.paint("33", s))
}

// StepStart marks a step as running. indent nests the steps of a called workflow.
func (u *UI) StepStart(indent string, n, total int, label, who string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.cur = &running{indent: indent, n: n, total: total, label: label, who: who, start: time.Now()}
	if !u.tty {
		u.println(fmt.Sprintf("%s▸ %d/%d %s", indent, n, total, u.cur.left()))
	}
}

// Enter prints the opening line of a step that runs another workflow; that
// workflow's own steps follow, indented.
func (u *UI) Enter(indent string, n, total int, label, who string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	r := &running{label: label, who: who}
	u.println(fmt.Sprintf("%s▸ %d/%d %s", indent, n, total, r.left()))
}

// Leave prints the closing line of a step that ran another workflow.
func (u *UI) Leave(indent string, ok bool, n, total int, label, who string, took time.Duration, note string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	sym := u.paint("32", "✓")
	if !ok {
		sym = u.paint("31", "✗")
	}
	r := &running{label: label, who: who}
	line := fmt.Sprintf("%s%s %d/%d %-28s %6s", indent, sym, n, total, r.left(), Dur(took))
	if note != "" {
		line += "   " + note
	}
	u.println(line)
}

// StepLine records the latest line of output from the running step.
func (u *UI) StepLine(line string) {
	clean := strings.TrimSpace(ansiRe.ReplaceAllString(line, ""))
	if clean == "" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.cur != nil {
		u.cur.last = clean
	}
	if u.verbose {
		u.println(u.paint("2", "    │ "+clean))
	}
}

// StepEnd prints the step's result line, an optional note, and preview lines.
func (u *UI) StepEnd(ok bool, note string, preview []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	r := u.cur
	if r == nil {
		return
	}
	sym := u.paint("32", "✓")
	if !ok {
		sym = u.paint("31", "✗")
	}
	line := fmt.Sprintf("%s%s %d/%d %-28s %6s", r.indent, sym, r.n, r.total, r.left(), Dur(time.Since(r.start)))
	if note != "" {
		line += "   " + note
	}
	u.println(line)
	u.cur = nil
	for _, p := range preview {
		u.println(u.paint("2", r.indent+"      "+p))
	}
}

func (u *UI) pause() {
	u.promptMu.Lock()
	u.mu.Lock()
	u.paused = true
	if u.tty {
		bell := ""
		if u.interactive {
			bell = "\a"
		}
		fmt.Fprint(u.out, "\r\033[K"+bell)
	}
	u.mu.Unlock()
}

func (u *UI) resume() {
	u.mu.Lock()
	u.paused = false
	for _, s := range u.queued {
		fmt.Fprintln(u.out, s)
	}
	u.queued = nil
	u.mu.Unlock()
	u.promptMu.Unlock()
}

func (u *UI) readLine(ctx context.Context) (string, error) {
	type res struct {
		s   string
		err error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := u.in.ReadString('\n')
		ch <- res{s, err}
	}()
	select {
	case r := <-ch:
		if r.err != nil && r.s == "" {
			return "", r.err
		}
		return strings.TrimSpace(r.s), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Confirm asks a yes/no question. asked is false when nobody can answer.
func (u *UI) Confirm(ctx context.Context, title string, detail []string) (ok, asked bool) {
	if !u.interactive {
		return false, false
	}
	u.pause()
	defer u.resume()
	fmt.Fprintf(u.out, "\n%s %s\n", u.paint("36", "?"), title)
	for _, d := range detail {
		fmt.Fprintf(u.out, "  %s\n", d)
	}
	fmt.Fprint(u.out, "  Continue? [y/n] ")
	ans, err := u.readLine(ctx)
	if err != nil {
		fmt.Fprintln(u.out)
		return false, true
	}
	if !u.tty {
		fmt.Fprintln(u.out, ans)
	}
	ans = strings.ToLower(ans)
	return ans == "y" || ans == "yes", true
}

// Ask shows a question from an agent and returns the typed answer. asked is
// false when nobody can answer.
func (u *UI) Ask(ctx context.Context, who, question string, options []string) (answer string, asked bool) {
	if !u.interactive {
		return "", false
	}
	u.pause()
	defer u.resume()
	fmt.Fprintf(u.out, "\n%s %s asks:\n", u.paint("36", "?"), who)
	for _, l := range strings.Split(strings.TrimSpace(question), "\n") {
		fmt.Fprintf(u.out, "  %s\n", l)
	}
	for i, o := range options {
		fmt.Fprintf(u.out, "  %d) %s\n", i+1, o)
	}
	fmt.Fprint(u.out, "  > ")
	ans, err := u.readLine(ctx)
	if err != nil {
		fmt.Fprintln(u.out)
		return "", true
	}
	if !u.tty {
		fmt.Fprintln(u.out, ans)
	}
	if n, err := strconv.Atoi(ans); err == nil && n >= 1 && n <= len(options) {
		ans = options[n-1]
	}
	fmt.Fprintln(u.out)
	return ans, true
}

// Dur formats a duration the way the step lines show it: 9s, 1m12s, 1h03m.
func Dur(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	}
	return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
}
