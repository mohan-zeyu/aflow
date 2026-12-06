// Package runner executes a workflow's steps in order. It owns the control
// flow (confirmations, loop-backs, budgets, nesting); agents and commands do
// the work.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/mohan-zeyu/aflow/internal/agents"
	"github.com/mohan-zeyu/aflow/internal/ask"
	"github.com/mohan-zeyu/aflow/internal/proc"
	"github.com/mohan-zeyu/aflow/internal/session"
	"github.com/mohan-zeyu/aflow/internal/ui"
	"github.com/mohan-zeyu/aflow/internal/workflow"
)

// Exit codes of a run.
const (
	ExitOK          = 0
	ExitFailed      = 1
	ExitPaused      = 3
	ExitInterrupted = 130
)

const (
	verdictAsk    = "End your reply with a final line that reads exactly `VERDICT: PASS` or `VERDICT: FAIL`."
	feedbackLines = 150
	feedbackBytes = 12000
	maxDepth      = 8 // workflows calling workflows calling workflows ...
)

// Options adjust a run.
type Options struct {
	Yes     bool   // answer every confirmation with yes; agents' questions get "decide yourself"
	Resumed bool   // this is `aflow resume`
	Home    string // aflow data folder
	Aflow   string // path of the aflow binary, for the ask_user tool
}

type run struct {
	ctx  context.Context
	st   *session.State
	u    *ui.UI
	o    Options
	sock string
	askF string
	now  string // who is running right now, for question prompts

	// resumeCheck is true until the first step of a resumed run starts: if
	// that step was cut off mid-run last time, the user is asked first.
	resumeCheck bool
}

// unit is one workflow being executed, at some nesting depth.
type unit struct {
	wf        *workflow.Workflow
	reg       *agents.Registry
	fr        *session.Frame
	dir       string // where its steps run
	outDir    string // where its steps' outputs are saved
	logPrefix string
	depth     int
}

type code int

const (
	done code = iota
	failed
	paused
	interrupted
)

// result of running one workflow.
type result struct {
	code     code
	final    string // the last step's output
	hard     bool   // failed in a way that going back to an earlier step cannot fix
	msg      string
	feedback string
	log      string
}

// outcome of one step.
type outcome struct {
	pass     bool
	hard     bool     // the run must stop; no loop-back
	stopped  bool     // interrupted by the user
	paused   bool     // a called workflow paused
	msg      string   // why it failed, for the final message
	final    string   // the step's final text, saved as its output
	feedback string   // what a loop-back target is told
	note     string   // shown on the step line
	preview  []string // shown under the step line
	log      string
}

// Run executes the workflow from where the session stands and returns an exit code.
func Run(ctx context.Context, wf *workflow.Workflow, st *session.State, reg *agents.Registry, u *ui.UI, o Options) int {
	r := &run{ctx: ctx, st: st, u: u, o: o, resumeCheck: o.Resumed}
	st.PID, st.Status = os.Getpid(), session.Running
	st.Save()

	if ln, err := ask.Listen(); err == nil {
		defer ln.Close()
		r.sock = ln.Path
		ask.Register(o.Home, st.Workspace, ln.Path)
		defer ask.Unregister(o.Home, st.Workspace)
		go ln.Serve(r.answer)
	}
	r.askF = filepath.Join(st.Dir(), "ask-mcp.json")
	cfg, _ := json.MarshalIndent(map[string]any{"mcpServers": map[string]any{"aflow": map[string]any{
		"type": "stdio", "command": o.Aflow, "args": []string{"ask-server", r.sock},
	}}}, "", "  ")
	os.WriteFile(r.askF, cfg, 0o600)

	root := &unit{wf: wf, reg: reg, fr: st.Frame, dir: filepath.Join(st.Workspace, st.Frame.Rel), outDir: st.OutputsDir()}
	if !isDir(root.dir) {
		root.dir = st.Workspace
	}
	r.header(root)
	started := time.Now()

	res := r.exec(root)
	switch res.code {
	case paused:
		return ExitPaused
	case interrupted:
		return ExitInterrupted
	case failed:
		st.Status = session.Failed
		st.Save()
		u.Line("")
		u.Line("%s", res.msg)
		if res.log != "" {
			u.Line("log     %s", tilde(res.log))
		}
		u.Line("resume  aflow resume %s", st.Short())
		return ExitFailed
	}
	st.Status = session.Completed
	st.Save()
	parts := []string{"Done in " + ui.Dur(time.Since(started))}
	if st.Loops > 0 {
		parts = append(parts, plural(st.Loops, "loop"))
	}
	if st.AgentCalls > 0 {
		parts = append(parts, plural(st.AgentCalls, "agent call"))
	}
	u.Line("")
	u.Line("%s · workspace %s", strings.Join(parts, " · "), tilde(st.Workspace))
	return ExitOK
}

func (r *run) header(root *unit) {
	parts := []string{"aflow " + root.wf.Name, plural(len(root.wf.Steps), "step")}
	if r.st.Branch != "" {
		parts = append(parts, "branch "+r.st.Branch)
	}
	if r.o.Resumed {
		parts = append(parts, fmt.Sprintf("resuming at step %d", root.fr.Step+1))
	}
	r.u.Line("%s", strings.Join(parts, " · "))
	r.u.Line("session %s · %s", r.st.Short(), tilde(r.st.Dir()))
	if root.dir != r.st.Workspace {
		r.u.Line("in      %s", filepath.ToSlash(root.fr.Rel))
	}
	if r.st.Note != "" {
		r.u.Line("note    %s", workflow.OneLine(r.st.Note, 200))
	}
	r.u.Line("")
}

func (r *run) interrupted() result {
	r.st.Status = session.Interrupted
	r.st.Save()
	r.u.Line("")
	r.u.Line("Interrupted. Resume with: aflow resume %s", r.st.Short())
	return result{code: interrupted}
}

func (r *run) paused(format string, a ...any) result {
	r.st.Status = session.Paused
	r.st.Save()
	r.u.Line("")
	r.u.Line(format, a...)
	r.u.Line("resume  aflow resume %s", r.st.Short())
	return result{code: paused}
}

// exec runs the steps of one workflow, starting at its frame's current step.
func (r *run) exec(w *unit) result {
	fr, total := w.fr, len(w.wf.Steps)
	indent := strings.Repeat("  ", w.depth)
	os.MkdirAll(w.outDir, 0o755)

	for fr.Step < total {
		if r.ctx.Err() != nil {
			return r.interrupted()
		}
		step := &w.wf.Steps[fr.Step]
		n := fr.Step + 1
		leaf := step.Workflow == ""
		reentering := !leaf && fr.Child != nil // resuming inside a called workflow

		if r.resumeCheck && !reentering {
			r.resumeCheck = false
			if fr.StepRunning && !r.o.Yes {
				ok, asked := r.u.Confirm(r.ctx, fmt.Sprintf("Step %d/%d (%s) was interrupted while it was running. Run it again?", n, total, step.Label()), nil)
				switch {
				case r.ctx.Err() != nil:
					return r.interrupted()
				case !asked:
					return r.paused("Step %d (%s) was interrupted mid-run and may have partly happened. Check it, then resume in a terminal or pass --yes to run it again.", n, step.Label())
				case !ok:
					return r.paused("Stopped before re-running step %d (%s).", n, step.Label())
				}
			}
		}
		if step.Confirm && !r.o.Yes && !reentering {
			ok, asked := r.u.Confirm(r.ctx, fmt.Sprintf("%d/%d %s", n, total, describe(step, r.vars(w))), diffStat(r.st.Workspace))
			switch {
			case r.ctx.Err() != nil:
				return r.interrupted()
			case !asked:
				return r.paused("Step %d (%s) needs your confirmation.", n, step.Label())
			case !ok:
				return r.paused("Stopped before step %d (%s) at your request.", n, step.Label())
			}
		}

		fr.StepRunning = true
		r.st.Save()
		var out outcome
		switch {
		case step.Agent != "":
			r.now = step.Agent
			r.u.StepStart(indent, n, total, step.Label(), step.Who())
			out = r.agentStep(w, step)
		case !leaf:
			out = r.workflowStep(w, step, n, total, indent)
		default:
			r.now = step.Label()
			r.u.StepStart(indent, n, total, step.Label(), step.Who())
			out = r.runStep(w, step)
		}
		if out.stopped {
			if leaf {
				r.u.StepEnd(false, "interrupted", nil)
				return r.interrupted()
			}
			return result{code: interrupted}
		}
		if out.paused {
			return result{code: paused}
		}
		fr.StepRunning = false
		if out.pass || out.final != "" {
			os.WriteFile(filepath.Join(w.outDir, step.Key()), []byte(out.final+"\n"), 0o644)
		}
		if leaf {
			r.u.StepEnd(out.pass, out.note, out.preview)
		}
		if out.pass {
			fr.Feedback = nil
			fr.Step++
			r.st.Save()
			continue
		}

		if !out.hard && step.OnFail != nil {
			key := step.Key()
			if fr.Fails[key] < step.OnFail.Max {
				fr.Fails[key]++
				r.st.Loops++
				fr.Feedback = &session.Feedback{From: step.Label(), Text: out.feedback}
				fr.Step = w.wf.StepIndex(step.OnFail.Goto)
				fr.Child = nil
				r.st.Save()
				r.u.Event(fmt.Sprintf("%s↩ back to %s (%d of %d)", indent, step.OnFail.Goto, fr.Fails[key], step.OnFail.Max))
				continue
			}
			out.msg = fmt.Sprintf("%s still fails after going back to %s %d time(s).", step.Label(), step.OnFail.Goto, step.OnFail.Max)
		}
		if out.msg == "" {
			out.msg = fmt.Sprintf("Step %d (%s) failed.", n, step.Label())
			if w.depth > 0 {
				out.msg = fmt.Sprintf("Step %d (%s) of %s failed.", n, step.Label(), fr.Name)
			}
		}
		r.st.Save()
		return result{code: failed, hard: out.hard, msg: out.msg, feedback: out.feedback, log: out.log}
	}

	final := ""
	if total > 0 {
		if data, err := os.ReadFile(filepath.Join(w.outDir, w.wf.Steps[total-1].Key())); err == nil {
			final = strings.TrimSpace(string(data))
		}
	}
	return result{code: done, final: final}
}

// answer handles one ask_user call from an agent.
func (r *run) answer(req ask.Request) string {
	if r.o.Yes || !r.u.Interactive() {
		r.u.Event(fmt.Sprintf("? %s asked: %s (nobody to answer; told to decide itself)", r.now, workflow.OneLine(req.Question, 200)))
		return ask.Unattended
	}
	ans, _ := r.u.Ask(r.ctx, r.now, req.Question, req.Options)
	if strings.TrimSpace(ans) == "" {
		return ask.Unattended
	}
	return ans
}

// vars are the values a workflow's prompts can use: its arguments, the
// outputs of its named steps, and the note for this run.
func (r *run) vars(w *unit) map[string]string {
	vars := map[string]string{workflow.NoteVar: r.st.Note}
	for k, v := range w.fr.Args {
		vars[k] = v
	}
	for i := range w.wf.Steps {
		if id := w.wf.Steps[i].ID; id != "" {
			if data, err := os.ReadFile(filepath.Join(w.outDir, id)); err == nil {
				vars[id] = strings.TrimSpace(string(data))
			}
		}
	}
	return vars
}

func (r *run) env(w *unit) []string {
	env := os.Environ()
	for k, v := range w.fr.Args {
		env = append(env, k+"="+v)
	}
	return append(env,
		"AFLOW_SESSION="+r.st.ID,
		"AFLOW_WORKSPACE="+r.st.Workspace,
		"AFLOW_OUTPUTS="+w.outDir,
		"AFLOW_NOTE="+r.st.Note,
		"AFLOW_ASK_SOCKET="+r.sock,
	)
}

// attempt returns the log path stem for the next attempt of a step.
func (r *run) attempt(w *unit, step *workflow.Step) string {
	key := step.Key()
	w.fr.Attempts[key]++
	return filepath.Join(r.st.LogsDir(), fmt.Sprintf("%s%02d-%s.%d", w.logPrefix, step.Index+1, key, w.fr.Attempts[key]))
}

func (r *run) runStep(w *unit, step *workflow.Step) outcome {
	stem := r.attempt(w, step)
	env := r.env(w)
	if fb := w.fr.Feedback; fb != nil {
		f := filepath.Join(r.st.Dir(), "feedback.txt")
		os.WriteFile(f, []byte(fb.Text+"\n"), 0o644)
		env = append(env, "AFLOW_FEEDBACK_FILE="+f)
	}
	shell := "sh"
	if _, err := exec.LookPath("bash"); err == nil {
		shell = "bash"
	}
	res := proc.Run(r.ctx, proc.Spec{
		Argv: []string{shell, "-c", step.Run}, Dir: w.dir, Env: env,
		LogPath: stem + ".log", LogCmd: step.Run, Timeout: step.Timeout, OnLine: r.u.StepLine,
	})
	out := outcome{log: stem + ".log", final: strings.TrimSpace(res.Stdout)}
	switch {
	case res.Interrupted:
		out.stopped = true
	case res.Err != nil:
		out.hard, out.msg = true, fmt.Sprintf("Could not start the shell: %v", res.Err)
	case res.TimedOut:
		out.hard, out.msg = true, fmt.Sprintf("%s timed out after %s.", step.Label(), step.Timeout)
		out.preview = lastLines(res.Tail, 3)
	case res.ExitCode != 0:
		out.note = fmt.Sprintf("exit %d", res.ExitCode)
		out.feedback = tail(res.Tail)
		out.preview = lastLines(res.Tail, 3)
	default:
		out.pass = true
		out.preview = lastLines(strings.Split(res.Stdout, "\n"), 1)
	}
	return out
}

func (r *run) agentStep(w *unit, step *workflow.Step) outcome {
	base := strings.TrimSpace(workflow.Render(step.Prompt, r.vars(w)))
	if r.st.Note != "" && !w.wf.UsesNote {
		base += "\n\nNote from the user for this run:\n" + r.st.Note
	}
	if fb := w.fr.Feedback; fb != nil {
		base += fmt.Sprintf("\n\nThe previous attempt did not pass. Step %q reported:\n\n%s", fb.From, fb.Text)
	}
	prompt := base
	if step.Verdict {
		prompt += "\n\n" + verdictAsk
	}

	for try := 1; ; try++ {
		out, final := r.callAgent(w, step, prompt)
		if out.stopped || out.hard || !step.Verdict {
			return out
		}
		switch parseVerdict(final) {
		case "PASS":
			out.note = "VERDICT: PASS"
			out.preview = firstLines(withoutLastLine(final), 2)
			return out
		case "FAIL":
			out.pass = false
			out.note = "VERDICT: FAIL"
			out.feedback = clip(final)
			out.preview = firstLines(withoutLastLine(final), 3)
			return out
		}
		if try == 2 {
			out.pass, out.hard = false, true
			out.msg = fmt.Sprintf("%s did not end its reply with a VERDICT line, even after being asked again.", step.Agent)
			return out
		}
		r.u.Event(fmt.Sprintf("  %s gave no verdict line; asking it again", step.Agent))
		prompt = base + "\n\nYour previous reply did not end with the required verdict line. " + verdictAsk
	}
}

// callAgent runs the agent once. On success out.pass is true and final holds its reply.
func (r *run) callAgent(w *unit, step *workflow.Step, prompt string) (out outcome, final string) {
	stem := r.attempt(w, step)
	promptFile, outFile := stem+".prompt.txt", stem+".out.txt"
	os.WriteFile(promptFile, []byte(prompt+"\n"), 0o644)
	out.log = stem + ".log"

	v := agents.Vars{Prompt: prompt, PromptFile: promptFile, Out: outFile, Ask: r.askF, AskSocket: r.sock, Aflow: r.o.Aflow}
	built, err := agents.Build(w.reg.Get(step.Agent), v)
	if err != nil {
		out.hard, out.msg = true, fmt.Sprintf("Agent %q: %v", step.Agent, err)
		return out, ""
	}
	shown := v
	shown.Prompt = "<prompt: " + promptFile + ">"
	logCmd := ""
	if b, err := agents.Build(w.reg.Get(step.Agent), shown); err == nil {
		logCmd = agents.Quote(b.Argv)
	}

	r.st.AgentCalls++
	res := proc.Run(r.ctx, proc.Spec{
		Argv: built.Argv, Dir: w.dir, Env: r.env(w), Stdin: built.Stdin,
		LogPath: out.log, LogCmd: logCmd, Timeout: step.Timeout, OnLine: r.u.StepLine,
	})
	final = strings.TrimSpace(res.Stdout)
	if built.UsesOut {
		if data, err := os.ReadFile(outFile); err == nil && strings.TrimSpace(string(data)) != "" {
			final = strings.TrimSpace(string(data))
		}
	}
	out.final = final
	switch {
	case res.Interrupted:
		out.stopped = true
	case res.Err != nil:
		out.hard, out.msg = true, fmt.Sprintf("Could not start agent %q (%s): %v", step.Agent, built.Argv[0], res.Err)
	case res.TimedOut:
		out.hard, out.msg = true, fmt.Sprintf("Agent %q timed out after %s.", step.Agent, step.Timeout)
		out.preview = lastLines(res.Tail, 5)
	case res.ExitCode != 0:
		out.note = fmt.Sprintf("exit %d", res.ExitCode)
		out.hard, out.msg = true, fmt.Sprintf("Agent %q exited with code %d. This looks like a problem with the agent itself (sign-in, quota, flags), so the run stops here.", step.Agent, res.ExitCode)
		out.preview = lastLines(res.Tail, 8)
	case final == "":
		out.note = "no reply"
		out.hard, out.msg = true, fmt.Sprintf("Agent %q finished without any reply.", step.Agent)
		out.preview = lastLines(res.Tail, 8)
	default:
		out.pass = true
		out.preview = firstLines(final, 2)
	}
	return out, final
}

// workflowStep runs another workflow as one step. The called workflow works
// in the folder it belongs to, inside the same workspace and session.
func (r *run) workflowStep(w *unit, step *workflow.Step, n, total int, indent string) outcome {
	fr := w.fr
	started := time.Now()
	refuse := func(format string, a ...any) outcome {
		r.u.Leave(indent, false, n, total, step.Label(), step.Who(), time.Since(started), "")
		return outcome{hard: true, msg: fmt.Sprintf(format, a...)}
	}

	child := fr.Child
	var callArgs []string
	if child == nil {
		if w.depth+1 >= maxDepth {
			return refuse("Workflows are nested more than %d deep at step %d (%s); is one calling itself?", maxDepth, n, step.Label())
		}
		var ref string
		ref, callArgs = step.Call(r.vars(w))
		source, err := workflow.Find(ref, fr.Owner, r.st.Origin, r.o.Home)
		if err != nil {
			return refuse("Step %d (%s): %v.", n, step.Label(), err)
		}
		file, _, err := r.st.SnapshotChild(source)
		if err != nil {
			return refuse("Step %d (%s): %v.", n, step.Label(), err)
		}
		rel, owner := fr.Rel, fr.Owner
		if dir, ok := workflow.OwnerDir(source); ok {
			if p, err := filepath.Rel(r.st.Origin, dir); err == nil && p != ".." && !strings.HasPrefix(p, ".."+string(filepath.Separator)) {
				rel, owner = p, dir
			}
		}
		child = session.NewFrame(ref, source, file, rel, owner, nil)
	}

	data, err := os.ReadFile(filepath.Join(r.st.Dir(), child.File))
	if err != nil {
		return refuse("Step %d (%s): %v.", n, step.Label(), err)
	}
	name := strings.TrimSuffix(filepath.Base(child.Source), filepath.Ext(child.Source))
	cwf, err := workflow.Parse(name, child.Source, data)
	if err != nil {
		return refuse("Step %d (%s): %v.", n, step.Label(), err)
	}
	reg, err := agents.Load(r.o.Home, cwf.Agents)
	if err == nil {
		err = cwf.CheckAgents(reg.Has, reg.Names())
	}
	if err != nil {
		return refuse("Step %d (%s): %v.", n, step.Label(), err)
	}
	dir := filepath.Join(r.st.Workspace, child.Rel)
	if !isDir(dir) {
		return refuse("Step %d (%s): the folder %s does not exist in the workspace. A new folder must be committed before a worktree can see it.", n, step.Label(), filepath.ToSlash(child.Rel))
	}
	if fr.Child == nil {
		vals, err := workflow.BindArgs(cwf, callArgs)
		if err != nil {
			return refuse("Step %d (%s): %v.", n, step.Label(), strings.Replace(err.Error(), "aflow "+cwf.Name, "workflow: "+child.Name, 1))
		}
		child.Args = vals
		fr.Attempts[step.Key()]++
		fr.Child = child
		r.st.Save()
	}

	// Show the workflow that was actually chosen, not the template text.
	label, who := workflow.OneLine(child.Name, 28), ""
	if step.ID != "" {
		label, who = step.ID, child.Name
	}
	if rel := filepath.ToSlash(child.Rel); child.Rel != fr.Rel && !strings.HasPrefix(child.Name, rel+"/") {
		who = strings.TrimSpace(who + "  in " + rel + "/")
	}
	r.u.Enter(indent, n, total, label, who)
	res := r.exec(&unit{
		wf: cwf, reg: reg, fr: child, dir: dir, depth: w.depth + 1,
		outDir:    filepath.Join(w.outDir, step.Key()+".steps"),
		logPrefix: fmt.Sprintf("%s%02d-%s.%d.", w.logPrefix, step.Index+1, step.Key(), fr.Attempts[step.Key()]),
	})
	switch res.code {
	case interrupted:
		return outcome{stopped: true}
	case paused:
		return outcome{paused: true}
	case failed:
		r.u.Leave(indent, false, n, total, label, who, time.Since(started), "")
		return outcome{hard: res.hard, msg: res.msg, feedback: res.feedback, log: res.log}
	}
	fr.Child = nil
	r.u.Leave(indent, true, n, total, label, who, time.Since(started), "")
	return outcome{pass: true, final: res.final}
}

var verdictRe = regexp.MustCompile(`^VERDICT:\s*(PASS|FAIL)\.?$`)

// parseVerdict reads the last non-blank line, ignoring markdown emphasis.
func parseVerdict(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	last := strings.ToUpper(strings.Trim(strings.TrimSpace(lines[len(lines)-1]), "*_`# "))
	last = strings.ReplaceAll(last, "*", "")
	if m := verdictRe.FindStringSubmatch(last); m != nil {
		return m[1]
	}
	return ""
}

// withoutLastLine drops the verdict line, which the step line already shows.
func withoutLastLine(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.LastIndex(text, "\n"); i >= 0 {
		return text[:i]
	}
	return ""
}

// describe says what a step is about to do, with its values filled in, for
// the confirmation prompt.
func describe(step *workflow.Step, vars map[string]string) string {
	switch {
	case step.Agent != "":
		return step.Agent + ": " + workflow.OneLine(workflow.Render(step.Prompt, vars), 120)
	case step.Workflow != "":
		ref, args := step.Call(vars)
		return "workflow: " + workflow.OneLine(strings.Join(append([]string{ref}, args...), " "), 120)
	}
	return "run: " + workflow.OneLine(step.Run, 120)
}

// diffStat summarises uncommitted changes in a git workspace.
func diffStat(dir string) []string {
	var out []string
	if stat, err := session.Git(dir, "diff", "--stat", "HEAD"); err == nil && stat != "" {
		lines := strings.Split(stat, "\n")
		out = append(out, strings.TrimSpace(lines[len(lines)-1]))
	}
	if status, err := session.Git(dir, "status", "--porcelain"); err == nil {
		n := 0
		for _, l := range strings.Split(status, "\n") {
			if strings.HasPrefix(l, "??") {
				n++
			}
		}
		if n > 0 {
			out = append(out, plural(n, "new file")+" not yet tracked")
		}
	}
	return out
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func tail(lines []string) string {
	if len(lines) > feedbackLines {
		lines = lines[len(lines)-feedbackLines:]
	}
	return clip(strings.Join(lines, "\n"))
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > feedbackBytes {
		s = "…" + strings.ToValidUTF8(s[len(s)-feedbackBytes:], "")
	}
	return s
}

func nonEmpty(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, workflow.OneLine(l, 110))
		}
	}
	return out
}

func firstLines(text string, n int) []string {
	lines := nonEmpty(strings.Split(text, "\n"))
	if len(lines) > n {
		lines = append(lines[:n:n], "…")
	}
	return lines
}

func lastLines(lines []string, n int) []string {
	lines = nonEmpty(lines)
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func tilde(path string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + path[len(home):]
	}
	return path
}
