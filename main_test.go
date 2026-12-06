package main

// End-to-end tests. They build the real binary and run it against stand-in
// agent scripts in testdata/bin, so no model is ever called.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mohan-zeyu/aflow/internal/session"
)

var aflowBin, stubDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "aflow-test-")
	if err != nil {
		panic(err)
	}
	aflowBin = filepath.Join(dir, "aflow")
	if out, err := exec.Command("go", "build", "-o", aflowBin, ".").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build failed: %v\n%s", err, out)
		os.Exit(1)
	}
	stubDir, _ = filepath.Abs(filepath.Join("testdata", "bin"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t                     *testing.T
	base, repo, home, log string
}

// newEnv makes a git repository with one commit (app.txt = "1") and an empty aflow home.
func newEnv(t *testing.T) *env {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, base: base, repo: filepath.Join(base, "repo"), home: filepath.Join(base, "home"), log: filepath.Join(base, "stub.log")}
	must(t, os.MkdirAll(e.repo, 0o755))
	e.git(e.repo, "init", "-q")
	write(t, filepath.Join(e.repo, "app.txt"), "1\n")
	e.git(e.repo, "add", ".")
	e.git(e.repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial")
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(content), 0o644))
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	must(t, err)
	return strings.TrimSpace(string(data))
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func (e *env) git(dir string, args ...string) string {
	e.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		e.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// wf saves a workflow in the repository's .aflow/workflows folder.
func (e *env) wf(name, body string) {
	write(e.t, filepath.Join(e.repo, ".aflow", "workflows", name+".yaml"), body)
}

type result struct {
	out  string
	code int
}

func (e *env) cmd(dir, stdin string, extraEnv []string, args ...string) *exec.Cmd {
	cmd := exec.Command(aflowBin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PATH="+stubDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"AFLOW_HOME="+e.home, "STUB_LOG="+e.log, "NO_COLOR=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = strings.NewReader(stdin)
	return cmd
}

func (e *env) runIn(dir, stdin string, extraEnv []string, args ...string) result {
	e.t.Helper()
	out, err := e.cmd(dir, stdin, extraEnv, args...).CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatalf("aflow %v: %v", args, err)
	}
	return result{string(out), code}
}

func (e *env) run(args ...string) result { return e.runIn(e.repo, "", nil, args...) }

// answer runs aflow as if a person were at the terminal, typing `stdin`.
func (e *env) answer(stdin string, args ...string) result {
	return e.runIn(e.repo, stdin, []string{"AFLOW_FORCE_INTERACTIVE=1"}, args...)
}

func (e *env) session() *session.State {
	e.t.Helper()
	all := session.List(e.home)
	if len(all) != 1 {
		e.t.Fatalf("want exactly one session, have %d", len(all))
	}
	return all[0]
}

// calls counts how often a stand-in agent was started.
func (e *env) calls(name string) int {
	data, _ := os.ReadFile(e.log)
	return strings.Count(string(data), "CALL "+name+" ")
}

func (r result) want(t *testing.T, code int, substrings ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit code %d, want %d\n%s", r.code, code, r.out)
	}
	for _, s := range substrings {
		if !strings.Contains(r.out, s) {
			t.Fatalf("output lacks %q\n%s", s, r.out)
		}
	}
}

func TestPlanImplementTestReviewLoop(t *testing.T) {
	e := newEnv(t)
	e.wf("fix", `
args: [n]
branch: fix/n-{{ n }}
steps:
  - id: plan
    agent: claude
    prompt: |
      STUB:SAY Set the value to {{ n }}.
  - id: implement
    agent: codex
    prompt: |
      Carry out: {{ plan }}
      STUB:WRITE app.txt 2
      STUB:WRITE_IF_FEEDBACK app.txt 42
  - run: test "$(cat app.txt)" = "$n" || { echo "got $(cat app.txt), want $n"; exit 1; }
    on_fail: implement
  - agent: agy
    verdict: true
    prompt: |
      STUB:VERDICT_IF app.txt 42
`)
	r := e.run("fix", "42")
	r.want(t, 0, "aflow fix · 4 steps · branch fix/n-42", "↩ back to implement (1 of 2)", "VERDICT: PASS", "Done in", "1 loop")
	if strings.ContainsAny(r.out, "\r\x1b") {
		t.Fatalf("piped output must be plain text, got control characters:\n%q", r.out)
	}

	st := e.session()
	if st.Status != session.Completed || st.Frame.Fails["step3"] != 1 || st.Branch != "fix/n-42" || !st.Worktree {
		t.Fatalf("unexpected state: %+v", st)
	}
	if got := read(t, filepath.Join(st.Workspace, "app.txt")); got != "42" {
		t.Fatalf("worktree app.txt = %q, want 42", got)
	}
	if got := read(t, filepath.Join(e.repo, "app.txt")); got != "1" {
		t.Fatalf("the main checkout was touched: app.txt = %q", got)
	}
	if got := read(t, filepath.Join(st.OutputsDir(), "plan")); got != "Set the value to 42." {
		t.Fatalf("plan output = %q", got)
	}
	second := read(t, filepath.Join(st.LogsDir(), "02-implement.2.prompt.txt"))
	for _, s := range []string{"Carry out: Set the value to 42.", "previous attempt did not pass", "got 2, want 42"} {
		if !strings.Contains(second, s) {
			t.Fatalf("second implement prompt lacks %q:\n%s", s, second)
		}
	}
	if e.calls("codex") != 2 || e.calls("claude") != 1 || e.calls("agy") != 1 {
		t.Fatalf("calls: claude=%d codex=%d agy=%d", e.calls("claude"), e.calls("codex"), e.calls("agy"))
	}
	log := read(t, e.log)
	for _, s := range []string{"claude -p", "--permission-mode auto", "--mcp-config", "codex exec --approve-for-me", " -o ", "agy -p", "--mode auto"} {
		if !strings.Contains(log, s) {
			t.Fatalf("built-in agent command lacks %q:\n%s", s, log)
		}
	}
}

func TestVerdictFailLoopsBack(t *testing.T) {
	e := newEnv(t)
	e.wf("review", `
steps:
  - id: implement
    agent: codex
    prompt: |
      STUB:WRITE app.txt bad
      STUB:WRITE_IF_FEEDBACK app.txt good
  - agent: agy
    verdict: true
    on_fail: { goto: implement, max: 1 }
    prompt: |
      STUB:VERDICT_IF app.txt good
`)
	e.run("review").want(t, 0, "VERDICT: FAIL", "↩ back to implement (1 of 1)", "VERDICT: PASS")
	st := e.session()
	if p := read(t, filepath.Join(st.LogsDir(), "01-implement.2.prompt.txt")); !strings.Contains(p, "does not contain good") {
		t.Fatalf("the reviewer's reply did not reach the implementer:\n%s", p)
	}
}

func TestMissingVerdict(t *testing.T) {
	t.Run("second reply has it", func(t *testing.T) {
		e := newEnv(t)
		e.wf("v", "steps:\n  - agent: agy\n    verdict: true\n    prompt: |\n      STUB:VERDICT_SECOND_CALL "+filepath.Join(e.base, "marker")+"\n")
		e.run("v").want(t, 0, "gave no verdict line; asking it again", "VERDICT: PASS")
		if e.calls("agy") != 2 {
			t.Fatalf("agy calls = %d, want 2", e.calls("agy"))
		}
	})
	t.Run("never", func(t *testing.T) {
		e := newEnv(t)
		e.wf("v", "steps:\n  - id: implement\n    run: echo x\n  - agent: agy\n    verdict: true\n    on_fail: implement\n    prompt: |\n      STUB:SAY seems fine\n")
		e.run("v").want(t, 1, "did not end its reply with a VERDICT line", "aflow resume")
		if e.calls("agy") != 2 {
			t.Fatalf("agy calls = %d, want 2 (no loop-back for a missing verdict)", e.calls("agy"))
		}
	})
}

func TestAgentProblemsStopTheRun(t *testing.T) {
	cases := []struct{ name, agent, prompt, want string }{
		{"empty reply", "claude", "STUB:EMPTY", "finished without any reply"},
		{"exit code", "claude", "STUB:EXIT 7", "exited with code 7"},
		{"missing binary", "ghost", "hello", `Could not start agent "ghost"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.wf("p", "agents:\n  ghost: no-such-binary-xyz {prompt}\nsteps:\n  - agent: "+c.agent+"\n    prompt: |\n      "+c.prompt+"\n  - run: echo never > never.txt\n")
			e.run("p").want(t, 1, c.want)
			st := e.session()
			if st.Status != session.Failed || exists(filepath.Join(st.Workspace, "never.txt")) {
				t.Fatalf("the run should have stopped at step 1: %+v", st)
			}
		})
	}
}

const askWorkflow = `
agents:
  asker: stubagent --ask-socket {ask_socket} --aflow {aflow} {prompt}
steps:
  - id: q
    agent: asker
    prompt: |
      STUB:ASK Which helper should I use?
`

func TestAskUser(t *testing.T) {
	t.Run("answered at the terminal", func(t *testing.T) {
		e := newEnv(t)
		e.wf("ask", askWorkflow)
		e.answer("utils.csv_row\n", "ask").want(t, 0, "asker asks:", "Which helper should I use?")
		if got := read(t, filepath.Join(e.session().OutputsDir(), "q")); got != "ANSWER: utils.csv_row" {
			t.Fatalf("agent received %q", got)
		}
	})
	t.Run("nobody there", func(t *testing.T) {
		e := newEnv(t)
		e.wf("ask", askWorkflow)
		e.run("ask").want(t, 0, "nobody to answer")
		if got := read(t, filepath.Join(e.session().OutputsDir(), "q")); !strings.HasPrefix(got, "ANSWER: No one is available") {
			t.Fatalf("agent received %q", got)
		}
	})
	t.Run("--yes", func(t *testing.T) {
		e := newEnv(t)
		e.wf("ask", askWorkflow)
		e.answer("ignored\n", "ask", "--yes").want(t, 0, "nobody to answer")
	})
}

const confirmWorkflow = `
steps:
  - run: echo one >> one.txt
  - confirm: true
    run: echo two > two.txt
`

func TestConfirmShowsFilledInPrompt(t *testing.T) {
	e := newEnv(t)
	e.wf("c", "args: [issue]\nsteps:\n  - agent: claude\n    confirm: true\n    prompt: Open a pull request for issue {{ issue }}.\n")
	r := e.answer("y\n", "c", "19")
	r.want(t, 0, "? 1/1 claude: Open a pull request for issue 19.")
	if strings.Contains(r.out, "{{") {
		t.Fatalf("the confirmation should show values, not placeholders:\n%s", r.out)
	}
}

func TestConfirm(t *testing.T) {
	t.Run("yes", func(t *testing.T) {
		e := newEnv(t)
		e.wf("c", confirmWorkflow)
		e.answer("y\n", "c").want(t, 0, "Continue? [y/n]", "1 new file not yet tracked")
		if !exists(filepath.Join(e.session().Workspace, "two.txt")) {
			t.Fatal("step 2 did not run")
		}
	})
	t.Run("no, then resume", func(t *testing.T) {
		e := newEnv(t)
		e.wf("c", confirmWorkflow)
		e.answer("n\n", "c").want(t, runnerPaused, "at your request", "aflow resume")
		st := e.session()
		if st.Status != session.Paused || exists(filepath.Join(st.Workspace, "two.txt")) {
			t.Fatalf("should be paused before step 2: %+v", st)
		}
		e.run("resume", st.Short(), "--yes").want(t, 0, "resuming at step 2", "Done in")
		if !exists(filepath.Join(st.Workspace, "two.txt")) || read(t, filepath.Join(st.Workspace, "one.txt")) != "one" {
			t.Fatal("resume should run step 2 once and not repeat step 1")
		}
	})
	t.Run("no terminal", func(t *testing.T) {
		e := newEnv(t)
		e.wf("c", confirmWorkflow)
		e.run("c").want(t, runnerPaused, "needs your confirmation")
	})
}

const runnerPaused = 3

func TestLoopBudgetSurvivesResume(t *testing.T) {
	e := newEnv(t)
	e.wf("b", `
steps:
  - id: implement
    agent: codex
    prompt: |
      STUB:SAY tried
  - run: echo still broken; exit 1
    on_fail: { goto: implement, max: 1 }
`)
	e.run("b").want(t, 1, "↩ back to implement (1 of 1)", "still fails after going back to implement 1 time(s)", "still broken")
	st := e.session()
	e.run("resume", st.Short()).want(t, 1, "still fails")
	if e.calls("codex") != 2 {
		t.Fatalf("codex calls = %d, want 2: resume must not refill the loop budget", e.calls("codex"))
	}
	if st = e.session(); st.Frame.Fails["step2"] != 1 || st.Status != session.Failed {
		t.Fatalf("unexpected state: %+v", st)
	}
}

func TestInterruptAndResume(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(e.base, "plain") // not a git repository
	write(t, filepath.Join(dir, ".aflow", "workflows", "slow.yaml"), `
workspace: .
steps:
  - run: if [ -f marker ]; then echo again; else touch marker; exec sleep 30; fi
  - run: echo finished > done.txt
`)
	cmd := e.cmd(dir, "", nil, "slow")
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	must(t, cmd.Start())
	deadline := time.Now().Add(10 * time.Second)
	for !exists(filepath.Join(dir, "marker")) {
		if time.Now().After(deadline) {
			t.Fatalf("step 1 never started:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	must(t, cmd.Process.Signal(os.Interrupt))
	err := cmd.Wait()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 130 {
		t.Fatalf("want exit 130 after Ctrl-C, got %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "Interrupted. Resume with: aflow resume") {
		t.Fatalf("missing resume hint:\n%s", out.String())
	}
	st := e.session()
	if st.Status != session.Interrupted || !st.Frame.StepRunning || st.Worktree || st.Workspace != dir {
		t.Fatalf("unexpected state: %+v", st)
	}

	e.runIn(dir, "", nil, "resume", st.Short()).want(t, runnerPaused, "was interrupted mid-run")
	if exists(filepath.Join(dir, "done.txt")) {
		t.Fatal("an interrupted step must not be replayed without a yes")
	}
	e.runIn(dir, "", nil, "resume", st.Short(), "--yes").want(t, 0, "Done in")
	if read(t, filepath.Join(dir, "done.txt")) != "finished" {
		t.Fatal("step 2 did not run after resume")
	}
}

func TestWorkspaceOptions(t *testing.T) {
	body := "args: [n]\nworkspace: ../ws-{{ n }}\nsteps:\n  - run: echo hi > hi.txt\n"
	t.Run("path from the workflow", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", body)
		e.run("w", "7").want(t, 0)
		want := filepath.Join(e.base, "ws-7")
		if st := e.session(); st.Workspace != want || !st.Worktree || !exists(filepath.Join(want, "hi.txt")) {
			t.Fatalf("workspace = %s, want %s", st.Workspace, want)
		}
	})
	t.Run("flag wins", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", body)
		want := filepath.Join(e.base, "elsewhere")
		e.run("w", "7", "--workspace", want).want(t, 0)
		if st := e.session(); st.Workspace != want {
			t.Fatalf("workspace = %s, want %s", st.Workspace, want)
		}
	})
	t.Run("existing folder is never overwritten", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", body)
		write(t, filepath.Join(e.base, "ws-7", "keep.txt"), "mine\n")
		e.run("w", "7").want(t, 1, "already exists and is not empty")
		if len(session.List(e.home)) != 0 || read(t, filepath.Join(e.base, "ws-7", "keep.txt")) != "mine" {
			t.Fatal("a refused run must leave nothing behind")
		}
	})
	t.Run("in place", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", body)
		e.run("w", "7", "--workspace", ".").want(t, 0)
		if st := e.session(); st.Worktree || !exists(filepath.Join(e.repo, "hi.txt")) {
			t.Fatalf("should have run in the repository itself: %+v", st)
		}
	})
	t.Run("no git, no worktree", func(t *testing.T) {
		e := newEnv(t)
		dir := filepath.Join(e.base, "plain")
		write(t, filepath.Join(dir, ".aflow", "workflows", "w.yaml"), "steps:\n  - run: echo hi\n")
		e.runIn(dir, "", nil, "w").want(t, 1, "not inside a git repository", "workspace: .")
	})
}

func TestCleanKeepsUncommittedWork(t *testing.T) {
	e := newEnv(t)
	e.wf("d", "steps:\n  - run: echo work > new.txt\n")
	e.run("d").want(t, 0)
	st := e.session()
	e.run("clean", st.Short()).want(t, 1, "uncommitted changes")
	e.run("clean", "--all").want(t, 0, "kept", "use --force")
	if !exists(filepath.Join(st.Workspace, "new.txt")) {
		t.Fatal("clean removed uncommitted work")
	}
	e.run("clean", st.Short(), "--force").want(t, 0, "removed", "branch "+st.Branch+" was kept")
	if exists(st.Workspace) || exists(st.Dir()) {
		t.Fatal("the session should be gone")
	}
	if wt := e.git(e.repo, "worktree", "list"); strings.Count(wt, "\n") != 0 {
		t.Fatalf("stale worktree entry:\n%s", wt)
	}
	if b := e.git(e.repo, "branch", "--list", st.Branch); b == "" {
		t.Fatal("the branch should be kept")
	}
}

func TestCustomAgentsAndLiteralPrompts(t *testing.T) {
	e := newEnv(t)
	e.wf("c", `
agents:
  echo-stdin: cat
  echo-file: cat {prompt_file}
steps:
  - id: a
    agent: echo-stdin
    prompt: it's "quoted" $HOME $(echo no) {{.NotOurs}}
  - id: b
    agent: echo-file
    prompt: "got: {{ a }}"
  - run: grep -q quoted "$AFLOW_OUTPUTS/a"
`)
	e.run("c").want(t, 0)
	st := e.session()
	want := `it's "quoted" $HOME $(echo no) {{.NotOurs}}`
	if got := read(t, filepath.Join(st.OutputsDir(), "a")); got != want {
		t.Fatalf("prompt was altered on the way to the agent:\n got %q\nwant %q", got, want)
	}
	if got := read(t, filepath.Join(st.OutputsDir(), "b")); got != "got: "+want {
		t.Fatalf("step output was not inserted literally: %q", got)
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"unknown key", "stepz: []\n", `unknown key "stepz"`},
		{"name key", "name: x\nsteps:\n  - run: ls\n", "named after its file"},
		{"no steps", "args: [a]\n", "at least one step"},
		{"run and agent", "steps:\n  - run: ls\n    agent: claude\n    prompt: hi\n", "both `run:` and `agent:`"},
		{"agent without prompt", "steps:\n  - agent: claude\n", "needs a `prompt:`"},
		{"unknown agent", "steps:\n  - agent: nobody\n    prompt: hi\n", `unknown agent "nobody"`},
		{"unknown step key", "steps:\n  - run: ls\n    mode: read_only\n", `unknown step key "mode"`},
		{"unknown template", "steps:\n  - agent: claude\n    prompt: do {{ thing }}\n", "neither an argument nor a step id"},
		{"later step", "steps:\n  - agent: claude\n    prompt: see {{ b }}\n  - id: b\n    run: ls\n", "runs later"},
		{"template in run", "args: [n]\nsteps:\n  - run: echo {{ n }}\n", "use $n"},
		{"on_fail forward", "steps:\n  - run: ls\n    on_fail: b\n  - id: b\n    run: ls\n", "earlier step"},
		{"on_fail unknown", "steps:\n  - run: ls\n    on_fail: nope\n", "not a step id"},
		{"on_fail without verdict", "steps:\n  - id: a\n    run: ls\n  - agent: claude\n    prompt: hi\n    on_fail: a\n", "needs `verdict: true`"},
		{"id clashes with arg", "args: [plan]\nsteps:\n  - id: plan\n    run: ls\n", "also an argument name"},
		{"duplicate id", "steps:\n  - id: a\n    run: ls\n  - id: a\n    run: ls\n", "used twice"},
		{"bad arg name", "args: [PATH]\nsteps:\n  - run: ls\n", "must be lowercase"},
		{"bad agent template", "agents:\n  x: \"tool 'unclosed\"\nsteps:\n  - run: ls\n", "unclosed quote"},
	}
	e := newEnv(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(e.base, "bad.yaml")
			write(t, path, c.body)
			e.run("validate", path).want(t, 2, c.want)
		})
	}
	if len(session.List(e.home)) != 0 {
		t.Fatal("validate must not create sessions")
	}
}

func TestArgumentsAndDryRun(t *testing.T) {
	e := newEnv(t)
	example, _ := filepath.Abs(filepath.Join("workflows", "fix_issue.yaml"))
	e.run("validate", example).want(t, 0, "usage: aflow fix_issue <issue>")
	e.run(example).want(t, 2, "missing argument <issue>")
	e.run(example, "19", "extra").want(t, 2, "too many arguments")
	e.run(example, "19", "--dry-run").want(t, 0, "dry run", "fix/issue-19", "--permission-mode auto", "codex exec --approve-for-me", "issue 19", "<output of plan>")
	if len(session.List(e.home)) != 0 || e.calls("claude") != 0 {
		t.Fatal("a dry run must not create a session or start an agent")
	}
	e.wf("hello", "description: Say hello.\nargs: [who=world]\nsteps:\n  - run: echo \"hello $who\"\n")
	e.run("list").want(t, 0, "aflow hello [who]", "Say hello.")
	e.run("hello", "--workspace", ".", "-v").want(t, 0, "hello world")
	e.run("sessions").want(t, 0, "completed")
}

// create runs `aflow --create ...` with a stand-in editor. edit is what the
// editor does (see testdata/bin/stubeditor); typed is what a person types.
func (e *env) create(dir, edit, typed string, args ...string) result {
	extra := []string{"VISUAL=", "EDITOR=stubeditor", "STUB_EDIT=" + edit}
	if typed != "" {
		extra = append(extra, "AFLOW_FORCE_INTERACTIVE=1")
	}
	return e.runIn(dir, typed, extra, append([]string{"--create"}, args...)...)
}

func TestCreateWorkflow(t *testing.T) {
	local := func(e *env, name string) string { return filepath.Join(e.repo, ".aflow", "workflows", name+".yaml") }
	global := func(e *env, name string) string { return filepath.Join(e.home, "workflows", name+".yaml") }

	t.Run("local, edited template is valid and runnable", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "append", "", "review", "--local").want(t, 0, "Created", "Run it with: aflow review <task>")
		body := read(t, local(e, "review"))
		if !strings.Contains(body, "aflow review") || strings.Contains(body, "__NAME__") || !strings.HasSuffix(body, "# edited") {
			t.Fatalf("unexpected file:\n%s", body)
		}
		e.run("list").want(t, 0, "aflow review <task>")
		e.run("review", "tidy up", "--dry-run").want(t, 0, "tidy up", "<output of plan>")
	})
	t.Run("global", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "append", "", "review", "--global").want(t, 0, "Created")
		if !exists(global(e, "review")) || exists(local(e, "review")) {
			t.Fatal("--global should write to the aflow home only")
		}
	})
	t.Run("asks where when no flag is given", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "append", "2\n", "review").want(t, 0, "Where should \"review\" be available?", "1) this project", "2) everywhere", "Created")
		if !exists(global(e, "review")) {
			t.Fatal("answering 2 should create a global workflow")
		}
		e.create(e.repo, "append", "1\n", "other").want(t, 0, "Created")
		if !exists(local(e, "other")) {
			t.Fatal("answering 1 should create a project workflow")
		}
	})
	t.Run("asks for the name too", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "append", "deploy\n1\n").want(t, 0, "Workflow name", "Created")
		if !exists(local(e, "deploy")) {
			t.Fatal("the typed name was not used")
		}
	})
	t.Run("no terminal and no flag", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "append", "", "review").want(t, 2, "--local", "--global")
		if exists(local(e, "review")) || exists(global(e, "review")) {
			t.Fatal("nothing should be written")
		}
	})
	t.Run("quitting without changes creates nothing", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "keep", "", "review", "--local").want(t, 1, "Nothing was changed")
		if exists(local(e, "review")) {
			t.Fatal("an untouched template must be removed")
		}
	})
	t.Run("invalid edit is kept and explained", func(t *testing.T) {
		e := newEnv(t)
		bad := filepath.Join(e.base, "bad.yaml")
		write(t, bad, "steps:\n  - agent: nobody\n    prompt: hi\n")
		e.create(e.repo, "file:"+bad, "", "review", "--local").want(t, 2, `unknown agent "nobody"`, "The file was kept", "aflow validate review")
		if !exists(local(e, "review")) {
			t.Fatal("the user's edit must not be thrown away")
		}
	})
	t.Run("never overwrites", func(t *testing.T) {
		e := newEnv(t)
		e.wf("review", "steps:\n  - run: echo mine\n")
		e.create(e.repo, "append", "", "review", "--local").want(t, 1, "already exists")
		if read(t, local(e, "review")) != "steps:\n  - run: echo mine" {
			t.Fatal("the existing workflow was changed")
		}
	})
	t.Run("bad names", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "append", "", "list", "--local").want(t, 2, "is an aflow command")
		e.create(e.repo, "append", "", "a/b", "--local").want(t, 2, "not a usable name")
		e.create(e.repo, "append", "", "x", "--local", "--global").want(t, 2, "pick one")
	})
	t.Run("editor fails", func(t *testing.T) {
		e := newEnv(t)
		e.create(e.repo, "fail", "", "review", "--local").want(t, 1, "did not finish cleanly", "template was left at")
	})
	t.Run("from a subfolder the project is still found", func(t *testing.T) {
		e := newEnv(t)
		sub := filepath.Join(e.repo, "src", "deep")
		must(t, os.MkdirAll(sub, 0o755))
		e.create(sub, "append", "", "review", "--local").want(t, 0, "Created")
		if !exists(local(e, "review")) {
			t.Fatal("a project workflow belongs at the repository root, not in the subfolder")
		}
		e.runIn(sub, "", nil, "list").want(t, 0, "aflow review <task>")
	})
}

// commit adds a tracked file to the repository, so worktrees contain it.
func (e *env) commit(rel, content string) {
	write(e.t, filepath.Join(e.repo, rel), content)
	e.git(e.repo, "add", rel)
	e.git(e.repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "add "+rel)
}

// component saves a workflow that belongs to a folder of the repository.
func (e *env) component(dir, name, body string) {
	write(e.t, filepath.Join(e.repo, dir, ".aflow", "workflows", name+".yaml"), body)
}

const billingFix = `
description: Fix a billing issue.
args: [issue]
steps:
  - id: where
    run: |
      echo "in $(basename "$PWD") for $issue; marker=$(cat marker.txt)"
  - agent: codex
    prompt: |
      STUB:WRITE fixed.txt {{ issue }}
      STUB:SAY billing fixed {{ issue }} ({{ where }})
`

// monorepo is a repository with two components, each carrying its own workflows.
func monorepo(t *testing.T) *env {
	e := newEnv(t)
	e.commit("services/billing/marker.txt", "billing\n")
	e.commit("web/marker.txt", "web\n")
	e.component("services/billing", "fix", billingFix)
	e.wf("top", `
description: Send an issue to the component it belongs to.
args: [issue]
steps:
  - id: component
    agent: claude
    prompt: |
      STUB:SAY services/billing
  - id: fix
    workflow: "{{ component }}/fix {{ issue }}"
  - run: cat "$AFLOW_OUTPUTS/fix"
`)
	return e
}

func TestTopWorkflowDispatchesToAComponent(t *testing.T) {
	e := monorepo(t)
	r := e.run("top", "19")
	r.want(t, 0,
		"▸ 2/3 fix          services/billing/fix", // the call, with the component the agent chose
		"  ▸ 1/2 where", "  ✓ 2/2 codex", // the component's steps, indented
		"✓ 2/3 fix",
		"billing fixed 19 (in billing for 19; marker=billing)",
		"2 agent calls")
	st := e.session()
	if got := read(t, filepath.Join(st.Workspace, "services", "billing", "fixed.txt")); got != "19" {
		t.Fatalf("the component's agent should work inside its folder; fixed.txt = %q", got)
	}
	if exists(filepath.Join(st.Workspace, "fixed.txt")) || exists(filepath.Join(e.repo, "services", "billing", "fixed.txt")) {
		t.Fatal("the file was written in the wrong place")
	}
	if got := read(t, filepath.Join(st.OutputsDir(), "fix")); got != "billing fixed 19 (in billing for 19; marker=billing)" {
		t.Fatalf("the component's last reply should be the step's output, got %q", got)
	}
	if st.Frame.Child != nil || st.Status != session.Completed {
		t.Fatalf("unexpected state: %+v", st.Frame)
	}
}

func TestComponentWorkflowsByNameAndPath(t *testing.T) {
	e := monorepo(t)
	billing := filepath.Join(e.repo, "services", "billing")

	e.run("list").want(t, 0, "aflow top <issue>", "aflow services/billing/fix <issue>", "Fix a billing issue.")
	e.runIn(billing, "", nil, "list").want(t, 0, "aflow fix <issue>", "aflow top <issue>", "(from the project root)")

	e.run("services/billing/fix", "7").want(t, 0, "in      services/billing")
	e.runIn(billing, "", nil, "fix", "8").want(t, 0, "in      services/billing")
	e.runIn(billing, "", nil, "top", "9").want(t, 0, "billing fixed 9")
	for _, s := range session.List(e.home) {
		if !exists(filepath.Join(s.Workspace, "services", "billing", "fixed.txt")) {
			t.Fatalf("session %s did not work inside services/billing", s.ID)
		}
	}
	e.run("web/fix", "1").want(t, 2, `no workflow "web/fix"`)
}

func TestCallsAreCheckedBeforeRunning(t *testing.T) {
	e := monorepo(t)
	cases := []struct{ name, body, want string }{
		{"missing", "steps:\n  - workflow: web/fix 1\n", `no workflow "web/fix"`},
		{"too few arguments", "steps:\n  - workflow: services/billing/fix\n", "is given 0 argument(s), but takes: services/billing/fix <issue>"},
		{"too many arguments", "steps:\n  - workflow: services/billing/fix 1 2\n", "is given 2 argument(s)"},
		{"calls itself", "steps:\n  - workflow: loop\n", "ends up calling itself"},
		{"workflow and run", "steps:\n  - workflow: top 1\n    run: ls\n", "more than one of"},
		{"verdict on workflow", "steps:\n  - workflow: top 1\n    verdict: true\n", "only applies to agent steps"},
		{"note as id", "steps:\n  - id: note\n    run: ls\n", "is the note given with -m"},
		{"note in run", "steps:\n  - run: echo {{ note }}\n", "use $AFLOW_NOTE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e.wf("loop", c.body)
			e.run("validate", "loop").want(t, 2, c.want)
			e.run("loop").want(t, 2, c.want)
		})
	}
	if len(session.List(e.home)) != 0 {
		t.Fatal("a workflow that fails its checks must not start")
	}
	e.run("top", "19", "--dry-run").want(t, 0, "decided at run time")
	e.wf("fixed", "steps:\n  - workflow: services/billing/fix 5\n")
	e.run("fixed", "--dry-run").want(t, 0, "workflow: services/billing/fix 5  (runs in services/billing/)", "    1/2 where", "STUB:WRITE fixed.txt 5")
}

func TestComponentFailureLoopsBackInTheCaller(t *testing.T) {
	e := monorepo(t)
	e.component("web", "check", `
steps:
  - run: |
      n=$(wc -l < ../attempts.txt | tr -d ' ')
      test "$n" -ge 2 || { echo "need two attempts, have $n"; exit 1; }
`)
	e.wf("release", `
steps:
  - id: prep
    run: echo attempt >> attempts.txt
  - workflow: web/check
    on_fail: prep
`)
	e.run("release").want(t, 0, "need two attempts, have 1", "✗ 2/2 web/check", "↩ back to prep (1 of 2)", "✓ 2/2 web/check", "1 loop")
}

func TestResumeContinuesInsideAComponent(t *testing.T) {
	e := monorepo(t)
	e.component("web", "gated", `
steps:
  - run: echo a >> a.txt
  - confirm: true
    run: echo b > b.txt
`)
	e.wf("ship", "steps:\n  - run: echo one >> one.txt\n  - workflow: web/gated\n  - run: echo done > done.txt\n")
	e.run("ship").want(t, runnerPaused, "needs your confirmation", "aflow resume")
	st := e.session()
	if st.Status != session.Paused || st.Frame.Step != 1 || st.Frame.Child == nil || st.Frame.Child.Step != 1 {
		t.Fatalf("should be paused inside the component: %+v child %+v", st.Frame, st.Frame.Child)
	}
	e.run("resume", st.Short(), "--yes").want(t, 0, "resuming at step 2", "  ✓ 2/2", "Done in")
	ws := st.Workspace
	if read(t, filepath.Join(ws, "one.txt")) != "one" || read(t, filepath.Join(ws, "web", "a.txt")) != "a" {
		t.Fatal("steps that had finished must not run again")
	}
	if !exists(filepath.Join(ws, "web", "b.txt")) || !exists(filepath.Join(ws, "done.txt")) {
		t.Fatal("the run should finish the component and then the caller")
	}
}

func TestNoteForOneRun(t *testing.T) {
	plain := "agents:\n  echo: cat\nsteps:\n  - id: a\n    agent: echo\n    prompt: Do the thing.\n  - id: n\n    run: echo \"note=$AFLOW_NOTE\"\n"
	placed := "agents:\n  echo: cat\nsteps:\n  - id: a\n    agent: echo\n    prompt: \"Plan. Guidance: {{ note }}\"\n  - id: b\n    agent: echo\n    prompt: Implement.\n"
	out := func(e *env, id string) string { return read(t, filepath.Join(e.session().OutputsDir(), id)) }

	t.Run("no note leaves prompts untouched", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", plain)
		e.run("w").want(t, 0)
		if out(e, "a") != "Do the thing." || out(e, "n") != "note=" {
			t.Fatalf("a=%q n=%q", out(e, "a"), out(e, "n"))
		}
	})
	t.Run("a note reaches every agent when no prompt places it", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", plain)
		e.run("w", "-m", "Keep the public API.").want(t, 0, "note    Keep the public API.")
		if out(e, "a") != "Do the thing.\n\nNote from the user for this run:\nKeep the public API." || out(e, "n") != "note=Keep the public API." {
			t.Fatalf("a=%q n=%q", out(e, "a"), out(e, "n"))
		}
	})
	t.Run("a placed note goes only there", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", placed)
		e.run("w", "--note", "Keep the public API.").want(t, 0)
		if out(e, "a") != "Plan. Guidance: Keep the public API." || out(e, "b") != "Implement." {
			t.Fatalf("a=%q b=%q", out(e, "a"), out(e, "b"))
		}
	})
	t.Run("a placed note is empty when none is given", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", placed)
		e.run("w").want(t, 0)
		if out(e, "a") != "Plan. Guidance:" {
			t.Fatalf("a=%q", out(e, "a"))
		}
	})
	t.Run("a note reaches the components a workflow calls", func(t *testing.T) {
		e := monorepo(t)
		e.run("top", "19", "-m", "Mind the tax rules.").want(t, 0)
		p := read(t, filepath.Join(e.session().LogsDir(), "02-fix.1.02-step2.1.prompt.txt"))
		if !strings.Contains(p, "Note from the user for this run:\nMind the tax rules.") {
			t.Fatalf("the component's agent did not get the note:\n%s", p)
		}
	})
	t.Run("resume adds to the note", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", "agents:\n  echo: cat\nsteps:\n  - run: test -f ok.txt\n  - id: a\n    agent: echo\n    prompt: Go.\n")
		e.run("w", "-m", "first").want(t, 1)
		st := e.session()
		write(t, filepath.Join(st.Workspace, "ok.txt"), "ok\n")
		e.run("resume", st.Short(), "-m", "second").want(t, 0)
		if got := out(e, "a"); got != "Go.\n\nNote from the user for this run:\nfirst\nsecond" {
			t.Fatalf("a=%q", got)
		}
	})
}

func TestEditForOneRun(t *testing.T) {
	editor := func(replacement string) []string {
		return []string{"VISUAL=", "EDITOR=stubeditor", "STUB_EDIT=file:" + replacement}
	}
	saved := "steps:\n  - run: echo original > out.txt\n"

	t.Run("the edit applies to this run only", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", saved)
		repl := filepath.Join(e.base, "repl.yaml")
		write(t, repl, "steps:\n  - run: echo edited > out.txt\n")
		e.runIn(e.repo, "", editor(repl), "w", "--edit").want(t, 0)
		if got := read(t, filepath.Join(e.session().Workspace, "out.txt")); got != "edited" {
			t.Fatalf("out.txt = %q", got)
		}
		if got := read(t, filepath.Join(e.repo, ".aflow", "workflows", "w.yaml")); got != strings.TrimSpace(saved) {
			t.Fatalf("the saved workflow was changed:\n%s", got)
		}
	})
	t.Run("an invalid edit runs nothing and leaves nothing", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", saved)
		repl := filepath.Join(e.base, "repl.yaml")
		write(t, repl, "steps:\n  - agent: nobody\n    prompt: hi\n")
		e.runIn(e.repo, "", editor(repl), "w", "--edit").want(t, 2, `unknown agent "nobody"`, "nothing was run")
		if len(session.List(e.home)) != 0 || strings.Count(e.git(e.repo, "worktree", "list"), "\n") != 0 {
			t.Fatal("a refused run must leave no session or worktree")
		}
	})
	t.Run("an invalid edit can be corrected", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", saved)
		repl := filepath.Join(e.base, "repl.yaml")
		write(t, repl, "steps:\n  - agent: nobody\n    prompt: hi\n")
		extra := append(editor(repl), "AFLOW_FORCE_INTERACTIVE=1")
		e.runIn(e.repo, "n\n", extra, "w", "--edit").want(t, 2, "Edit again? [y/n]", "nothing was run")
	})
	t.Run("resume with an edit", func(t *testing.T) {
		e := newEnv(t)
		e.wf("w", "steps:\n  - run: echo first >> log.txt\n  - run: exit 1\n")
		e.run("w").want(t, 1)
		st := e.session()
		repl := filepath.Join(e.base, "repl.yaml")
		write(t, repl, "steps:\n  - run: echo first >> log.txt\n  - run: echo repaired >> log.txt\n")
		e.runIn(e.repo, "", editor(repl), "resume", st.Short(), "--edit").want(t, 0, "resuming at step 2")
		if got := read(t, filepath.Join(st.Workspace, "log.txt")); got != "first\nrepaired" {
			t.Fatalf("log.txt = %q", got)
		}
	})
}

func TestCreateInThisFolder(t *testing.T) {
	e := monorepo(t)
	web := filepath.Join(e.repo, "web")
	e.create(web, "append", "", "lint", "--here").want(t, 0, "Created")
	if !exists(filepath.Join(web, ".aflow", "workflows", "lint.yaml")) {
		t.Fatal("--here should save in the current folder")
	}
	e.create(web, "append", "1\n", "audit").want(t, 0, "1) this folder", "2) this project", "3) everywhere", "Created")
	if !exists(filepath.Join(web, ".aflow", "workflows", "audit.yaml")) {
		t.Fatal("answering 1 inside a component should save there")
	}
	e.run("list").want(t, 0, "aflow web/lint <task>")
}

func TestGuideMatchesTheTool(t *testing.T) {
	e := newEnv(t)
	plain := e.run("guide")
	plain.want(t, 0, "# aflow workflows", "on_fail", "{{ note }}", "aflow validate")
	if strings.HasPrefix(plain.out, "---") {
		t.Fatal("the plain guide should not start with skill metadata")
	}
	e.run("guide", "--skill").want(t, 0, "---\nname: aflow\ndescription:")

	// Every YAML example in the guide that is a whole workflow must be valid.
	n := 0
	for _, block := range strings.Split(plain.out, "```yaml\n")[1:] {
		body := block[:strings.Index(block, "```")]
		if !strings.Contains(body, "\nsteps:") && !strings.HasPrefix(body, "steps:") {
			continue
		}
		n++
		e.component("services/billing", "fix", "args: [issue]\nsteps:\n  - run: echo fix\n")
		e.component("services/billing", "check", "steps:\n  - run: echo check\n")
		path := filepath.Join(e.repo, ".aflow", "workflows", fmt.Sprintf("guide%d.yaml", n))
		write(t, path, body)
		e.run("validate", path).want(t, 0, "ok:")
	}
	if n < 2 {
		t.Fatalf("expected at least two full workflow examples in the guide, found %d", n)
	}
}
