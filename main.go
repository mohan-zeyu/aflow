// aflow runs a YAML workflow of coding agents and shell commands as one command.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/mohan-zeyu/aflow/internal/agents"
	"github.com/mohan-zeyu/aflow/internal/ask"
	"github.com/mohan-zeyu/aflow/internal/runner"
	"github.com/mohan-zeyu/aflow/internal/session"
	"github.com/mohan-zeyu/aflow/internal/ui"
	"github.com/mohan-zeyu/aflow/internal/workflow"
)

// version is set by the release build (-ldflags "-X main.version=..."). A
// binary from `go install` reports its module version instead.
var version = "dev"

func versionString() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return version
}

const usage = `aflow runs a YAML workflow of coding agents and shell commands.

Usage:
  aflow <workflow> [args...]     run a workflow: a name, a folder's workflow
                                 (services/billing/fix), or a path to a .yaml file
  aflow --create <name>          write a new workflow from a template in your editor
  aflow list                     list the workflows you can run from here
  aflow validate <workflow>      check a workflow without running it
  aflow sessions                 list past and current runs
  aflow resume <session>         continue a run that stopped
  aflow clean <session> | --all  remove a run's worktree and folder (branches are kept)
  aflow setup                    register the ask_user tool with agents that need it once
  aflow guide                    print the workflow-writing guide for coding agents
                                 (aflow guide --skill prints it as a SKILL.md)

Flags:
  -m, --note <text>    a note for this run only; goes where a prompt says {{ note }},
                       or to every agent when no prompt does. Also works with resume.
  --edit               open this run's copy of the workflow in your editor first;
                       the saved workflow is not changed. Also works with resume.
  --dry-run            show what would run, without running anything
  --yes, -y            answer every confirmation with yes; agents' questions get "decide yourself"
  --workspace <path>   where the steps run ("." = the project itself, no worktree)
  --verbose, -v        print every line the agents and commands produce
  --force              with clean: also remove worktrees that have uncommitted changes
  --here, --local, --global
                       with --create: save in this folder, in this project,
                       or in ~/.aflow for every project

Any folder can have its own workflows in <folder>/.aflow/workflows/. They run in
that folder. ~/.aflow/workflows/ holds workflows available everywhere.
`

const exitUsage = 2

// stdin is shared by everything that reads answers, so no reader swallows
// input meant for the next one.
var stdin = bufio.NewReader(os.Stdin)

type flags struct {
	yes, dryRun, verbose, force, all, help bool
	create, here, local, global, edit      bool
	skill                                  bool
	workspace, note                        string
	hasWorkspace                           bool
}

func parseFlags(args []string) (flags, []string, error) {
	var f flags
	var pos []string
	value := func(i *int, name string) (string, error) {
		if *i+1 >= len(args) {
			return "", fmt.Errorf("%s needs a value", name)
		}
		*i++
		return args[*i], nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		var err error
		switch {
		case a == "--":
			return f, append(pos, args[i+1:]...), nil
		case a == "--yes" || a == "-y":
			f.yes = true
		case a == "--dry-run":
			f.dryRun = true
		case a == "--verbose" || a == "-v":
			f.verbose = true
		case a == "--force":
			f.force = true
		case a == "--all":
			f.all = true
		case a == "--help" || a == "-h":
			f.help = true
		case a == "--create":
			f.create = true
		case a == "--here":
			f.here = true
		case a == "--local":
			f.local = true
		case a == "--global":
			f.global = true
		case a == "--edit":
			f.edit = true
		case a == "--skill":
			f.skill = true
		case a == "-m" || a == "--note":
			f.note, err = value(&i, a)
		case strings.HasPrefix(a, "--note="):
			f.note = strings.TrimPrefix(a, "--note=")
		case a == "--workspace":
			f.workspace, err = value(&i, a)
			f.hasWorkspace = true
		case strings.HasPrefix(a, "--workspace="):
			f.workspace, f.hasWorkspace = strings.TrimPrefix(a, "--workspace="), true
		case strings.HasPrefix(a, "--"):
			err = fmt.Errorf("unknown flag %s (see `aflow --help`)", a)
		default:
			pos = append(pos, a)
		}
		if err != nil {
			return f, nil, err
		}
	}
	return f, pos, nil
}

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	if len(args) > 0 && args[0] == "ask-server" {
		return cmdAskServer(args[1:])
	}
	f, pos, err := parseFlags(args)
	if err != nil {
		return fail(exitUsage, err)
	}
	if f.help || (len(pos) == 0 && !f.create) {
		fmt.Print(usage)
		return 0
	}
	home := session.Home()
	cwd, err := os.Getwd()
	if err != nil {
		return fail(1, err)
	}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	if f.create {
		return cmdCreate(pos, cwd, home, f)
	}
	switch cmd, rest := pos[0], pos[1:]; cmd {
	case "help":
		fmt.Print(usage)
		return 0
	case "version":
		fmt.Println("aflow", versionString())
		return 0
	case "list":
		return cmdList(cwd, home)
	case "sessions":
		return cmdSessions(home)
	case "setup":
		return cmdSetup()
	case "guide":
		return cmdGuide(f)
	case "validate":
		if len(rest) != 1 {
			return fail(exitUsage, errors.New("usage: aflow validate <workflow>"))
		}
		return cmdValidate(rest[0], cwd, home)
	case "resume":
		if len(rest) != 1 {
			return fail(exitUsage, errors.New("usage: aflow resume <session> [-m <note>] [--edit]"))
		}
		return cmdResume(rest[0], home, f)
	case "clean":
		return cmdClean(rest, home, f)
	case "run":
		if len(rest) == 0 {
			return fail(exitUsage, errors.New("usage: aflow run <workflow> [args...]"))
		}
		return cmdRun(rest[0], rest[1:], cwd, home, f)
	default:
		return cmdRun(cmd, rest, cwd, home, f)
	}
}

func fail(code int, err error) int {
	fmt.Fprintln(os.Stderr, "aflow:", err)
	return code
}

func nameOf(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// inside reports whether dir is root or a folder below it.
func inside(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ownerOf is the folder a workflow's names resolve from and where its steps
// run: the folder that carries it, or `fallback` for global workflows and
// plain file paths.
func ownerOf(path, root, fallback string) string {
	if dir, ok := workflow.OwnerDir(path); ok && inside(root, dir) {
		return dir
	}
	return fallback
}

// load reads a workflow and checks it against the known agents.
func load(path, name, home string) (*workflow.Workflow, *agents.Registry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	wf, err := workflow.Parse(name, path, data)
	if err != nil {
		return nil, nil, err
	}
	reg, err := agents.Load(home, wf.Agents)
	if err != nil {
		return nil, nil, err
	}
	if err := wf.CheckAgents(reg.Has, reg.Names()); err != nil {
		return nil, nil, err
	}
	return wf, reg, nil
}

// checkCalls validates every workflow a workflow calls by a fixed name,
// recursively, before anything runs. Names built from run-time values are
// checked when their step is reached.
func checkCalls(wf *workflow.Workflow, owner, root, home string, stack []string) error {
	for i := range wf.Steps {
		s := &wf.Steps[i]
		ref, nargs, ok := s.StaticCall()
		if s.Workflow == "" || !ok {
			continue
		}
		at := func(err error) error {
			return fmt.Errorf("%s:%d: step %d: %v", wf.Path, s.Line, i+1, err)
		}
		path, err := workflow.Find(ref, owner, root, home)
		if err != nil {
			return at(err)
		}
		for _, seen := range stack {
			if seen == path {
				return at(fmt.Errorf("workflow %q ends up calling itself", ref))
			}
		}
		child, _, err := load(path, nameOf(path), home)
		if err != nil {
			return err
		}
		required := 0
		for _, a := range child.Args {
			if !a.HasDefault {
				required++
			}
		}
		if nargs < required || nargs > len(child.Args) {
			return at(fmt.Errorf("workflow %q is given %d argument(s), but takes: %s",
				ref, nargs, strings.TrimPrefix(child.UsageAs(ref), "aflow ")))
		}
		if err := checkCalls(child, ownerOf(path, root, owner), root, home, append(stack, path)); err != nil {
			return err
		}
	}
	return nil
}

func newUI(f flags) *ui.UI {
	return ui.New(ui.Options{Interactive: isInteractive() && !f.yes, Verbose: f.verbose, In: stdin})
}

func execute(wf *workflow.Workflow, st *session.State, reg *agents.Registry, home string, f flags, resumed bool) int {
	exe, err := os.Executable()
	if err != nil {
		exe = "aflow"
	}
	u := newUI(f)
	defer u.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runner.Run(ctx, wf, st, reg, u, runner.Options{Yes: f.yes, Resumed: resumed, Home: home, Aflow: exe})
}

// editForRun opens the run's own copy of the workflow in the editor until it
// is valid or the user gives up.
func editForRun(st *session.State, owner, home string) (*workflow.Workflow, *agents.Registry, error) {
	path := st.WorkflowFile()
	for {
		if err := openEditor(path); err != nil {
			return nil, nil, err
		}
		wf, reg, err := load(path, st.Workflow, home)
		if err == nil {
			err = checkCalls(wf, owner, st.Origin, home, []string{st.Frame.Source})
		}
		if err == nil {
			return wf, reg, nil
		}
		fmt.Fprintln(os.Stderr, "aflow:", err)
		if !isInteractive() {
			return nil, nil, errors.New("the edited workflow is not valid")
		}
		fmt.Print("Edit again? [y/n] ")
		line, _ := stdin.ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
			return nil, nil, errors.New("the edited workflow is not valid")
		}
	}
}

func cmdRun(ref string, wfArgs []string, cwd, home string, f flags) int {
	root := workflow.Root(cwd)
	path, err := workflow.Resolve(ref, cwd, root, home)
	if err != nil {
		return fail(exitUsage, err)
	}
	wf, reg, err := load(path, nameOf(path), home)
	if err != nil {
		return fail(exitUsage, err)
	}
	owner := ownerOf(path, root, cwd)
	if err := checkCalls(wf, owner, root, home, []string{path}); err != nil {
		return fail(exitUsage, err)
	}
	vals, err := workflow.BindArgs(wf, wfArgs)
	if err != nil {
		return fail(exitUsage, err)
	}
	workspace := wf.Workspace
	if f.hasWorkspace {
		workspace = f.workspace
	}
	workspace = workflow.Render(workspace, vals)
	branch := workflow.Render(wf.Branch, vals)
	if f.dryRun {
		fmt.Printf("aflow %s · %d steps · dry run (nothing is executed)\n", wf.Name, len(wf.Steps))
		switch {
		case workspace == ".":
			fmt.Println("workspace: the project itself, no worktree")
		case workspace == "":
			fmt.Println("workspace: a new git worktree under ~/.aflow/sessions/<session>/worktree")
		default:
			fmt.Printf("workspace: a new git worktree at %s\n", workspace)
		}
		if branch != "" && workspace != "." {
			fmt.Println("branch:   ", branch)
		}
		if f.note != "" {
			fmt.Println("note:     ", workflow.OneLine(f.note, 200))
		}
		return dryRun(wf, reg, vals, f.note, owner, root, home, "")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail(1, err)
	}
	rel, _ := filepath.Rel(root, owner)
	st, notices, err := session.Create(session.CreateOpts{
		Home: home, Cwd: cwd, Origin: root, Rel: rel, Owner: owner, Name: wf.Name, Source: path,
		WorkflowData: data, Args: vals, Note: f.note, Workspace: workspace, Branch: branch,
	})
	if err != nil {
		return fail(1, err)
	}
	for _, n := range notices {
		fmt.Println("note:", n)
	}
	if f.edit {
		if wf, reg, err = editForRun(st, owner, home); err == nil {
			_, err = workflow.BindArgs(wf, wfArgs)
		}
		if err != nil {
			session.Clean(st, true)
			return fail(exitUsage, fmt.Errorf("%v; nothing was run", err))
		}
	}
	return execute(wf, st, reg, home, f, false)
}

func cmdResume(ref, home string, f flags) int {
	st, err := session.Find(home, ref)
	if err != nil {
		return fail(exitUsage, err)
	}
	switch {
	case st.Status == session.Completed:
		fmt.Printf("Session %s already completed. Workspace: %s\n", st.Short(), st.Workspace)
		return 0
	case st.Status == session.Running && st.Alive():
		return fail(1, fmt.Errorf("session %s is still running (process %d)", st.Short(), st.PID))
	}
	if _, err := os.Stat(st.Workspace); err != nil {
		return fail(1, fmt.Errorf("the workspace %s no longer exists", st.Workspace))
	}
	wf, reg, err := load(st.WorkflowFile(), st.Workflow, home)
	if err != nil {
		return fail(1, err)
	}
	if f.edit {
		before, _ := os.ReadFile(st.WorkflowFile())
		if wf, reg, err = editForRun(st, st.Frame.Owner, home); err != nil {
			os.WriteFile(st.WorkflowFile(), before, 0o644)
			return fail(exitUsage, fmt.Errorf("%v; the run's workflow was left as it was", err))
		}
		if st.Frame.Step > len(wf.Steps) {
			st.Frame.Step = len(wf.Steps)
		}
	}
	if f.note != "" {
		if st.Note != "" {
			st.Note += "\n"
		}
		st.Note += f.note
		st.Save()
	}
	return execute(wf, st, reg, home, f, true)
}

// dryRun prints what each step would do, following calls to other workflows
// whose names are fixed.
func dryRun(wf *workflow.Workflow, reg *agents.Registry, vals map[string]string, note, owner, root, home, indent string) int {
	vars := map[string]string{workflow.NoteVar: note}
	for k, v := range vals {
		vars[k] = v
	}
	for i := range wf.Steps {
		if id := wf.Steps[i].ID; id != "" {
			vars[id] = "<output of " + id + ">"
		}
	}
	for i := range wf.Steps {
		s := &wf.Steps[i]
		var tags []string
		if s.Confirm {
			tags = append(tags, "asks for confirmation first")
		}
		if s.Verdict {
			tags = append(tags, "must end with VERDICT: PASS or FAIL")
		}
		if s.OnFail != nil {
			tags = append(tags, fmt.Sprintf("on failure goes back to %s, up to %d time(s)", s.OnFail.Goto, s.OnFail.Max))
		}
		suffix := ""
		if len(tags) > 0 {
			suffix = "  (" + strings.Join(tags, "; ") + ")"
		}
		fmt.Printf("\n%s%d/%d %s%s\n", indent, i+1, len(wf.Steps), s.Key(), suffix)
		switch {
		case s.Workflow != "":
			ref, args := s.Call(vars)
			if _, _, static := s.StaticCall(); !static {
				fmt.Printf("%s    workflow: %s\n%s    (which workflow runs is decided at run time)\n", indent, s.Workflow, indent)
				continue
			}
			path, err := workflow.Find(ref, owner, root, home)
			if err != nil {
				return fail(exitUsage, err)
			}
			child, creg, err := load(path, nameOf(path), home)
			if err != nil {
				return fail(exitUsage, err)
			}
			cvals, err := workflow.BindArgs(child, args)
			if err != nil {
				return fail(exitUsage, err)
			}
			cowner := ownerOf(path, root, owner)
			where := "the same folder"
			if rel, err := filepath.Rel(root, cowner); err == nil && rel != "." {
				where = filepath.ToSlash(rel) + "/"
			} else if cowner == root {
				where = "the project root"
			}
			fmt.Printf("%s    workflow: %s  (runs in %s)\n", indent, strings.Join(append([]string{ref}, args...), " "), where)
			if code := dryRun(child, creg, cvals, note, cowner, root, home, indent+"    "); code != 0 {
				return code
			}
		case s.Agent == "":
			var env []string
			for _, a := range wf.Args {
				env = append(env, a.Name+"="+vals[a.Name])
			}
			if len(env) > 0 {
				fmt.Printf("%s    env: %s\n", indent, strings.Join(env, " "))
			}
			printIndented(indent+"    $ ", s.Run)
		default:
			b, err := agents.Build(reg.Get(s.Agent), agents.Vars{
				Prompt: "<prompt>", PromptFile: "<prompt file>", Out: "<reply file>",
				Ask: "<ask config>", AskSocket: "<ask socket>", Aflow: "aflow",
			})
			if err != nil {
				return fail(exitUsage, err)
			}
			fmt.Printf("%s    $ %s\n", indent, agents.Quote(b.Argv))
			if b.Stdin != "" {
				fmt.Printf("%s    (the prompt is sent on standard input)\n", indent)
			}
			prompt := strings.TrimSpace(workflow.Render(s.Prompt, vars))
			if note != "" && !wf.UsesNote {
				prompt += "\n\nNote from the user for this run:\n" + note
			}
			printIndented(indent+"    | ", prompt)
		}
	}
	return 0
}

func printIndented(prefix, text string) {
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		fmt.Println(prefix + l)
	}
}

func cmdValidate(ref, cwd, home string) int {
	root := workflow.Root(cwd)
	path, err := workflow.Resolve(ref, cwd, root, home)
	if err != nil {
		return fail(exitUsage, err)
	}
	wf, _, err := load(path, nameOf(path), home)
	if err == nil {
		err = checkCalls(wf, ownerOf(path, root, cwd), root, home, []string{path})
	}
	if err != nil {
		return fail(exitUsage, err)
	}
	fmt.Printf("ok: %s (%d steps)\nusage: %s\n", path, len(wf.Steps), wf.Usage())
	return 0
}

func cmdList(cwd, home string) int {
	entries := workflow.List(cwd, workflow.Root(cwd), home)
	if len(entries) == 0 {
		fmt.Println("No workflows yet. Create one with: aflow --create <name>")
		return 0
	}
	for _, e := range entries {
		wf, err := workflow.Load(e.Path)
		if err != nil {
			fmt.Printf("%-34s  (invalid: %v)\n", "aflow "+e.Ref, err)
			continue
		}
		line := fmt.Sprintf("%-34s  %s", wf.UsageAs(e.Ref), wf.Description)
		if e.From != "" {
			line = strings.TrimRight(line, " ") + "  (" + e.From + ")"
		}
		fmt.Println(strings.TrimRight(line, " "))
	}
	return 0
}

func cmdSessions(home string) int {
	all := session.List(home)
	if len(all) == 0 {
		fmt.Println("No sessions.")
		return 0
	}
	for _, s := range all {
		status := s.Status
		if status == session.Running && !s.Alive() {
			status = "stale"
		}
		at := fmt.Sprintf("at step %d", s.Frame.Step+1)
		if status == session.Completed {
			at = ""
		}
		fmt.Printf("%-40s  %-11s  %-10s  %s\n", s.ID, status, at, s.Workspace)
	}
	return 0
}

func cmdClean(rest []string, home string, f flags) int {
	if f.all {
		for _, s := range session.List(home) {
			switch err := session.Clean(s, f.force); {
			case err == nil:
				fmt.Println("removed", s.ID)
			case errors.Is(err, session.ErrDirty):
				fmt.Printf("kept    %s (uncommitted changes in %s; use --force to remove anyway)\n", s.ID, s.Workspace)
			default:
				fmt.Printf("kept    %s (%v)\n", s.ID, err)
			}
		}
		return 0
	}
	if len(rest) != 1 {
		return fail(exitUsage, errors.New("usage: aflow clean <session> | --all  [--force]"))
	}
	s, err := session.Find(home, rest[0])
	if err != nil {
		return fail(exitUsage, err)
	}
	if err := session.Clean(s, f.force); err != nil {
		if errors.Is(err, session.ErrDirty) {
			return fail(1, fmt.Errorf("%s has uncommitted changes; commit them, or pass --force to discard them", s.Workspace))
		}
		return fail(1, err)
	}
	fmt.Println("removed", s.ID)
	if s.Branch != "" {
		fmt.Printf("branch %s was kept\n", s.Branch)
	}
	return 0
}

func cmdSetup() int {
	exe, err := os.Executable()
	if err != nil {
		return fail(1, err)
	}
	fmt.Println("claude and codex receive the ask_user tool on every run; nothing to set up for them.")
	if _, err := exec.LookPath("agy"); err != nil {
		fmt.Println("agy is not installed; nothing else to do.")
		return 0
	}
	fmt.Printf("Registering the ask_user tool with Antigravity:\n  agy mcp add aflow %s ask-server\n", exe)
	cmd := exec.Command("agy", "mcp", "add", "aflow", exe, "ask-server")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fail(1, fmt.Errorf("agy mcp add failed: %v", err))
	}
	fmt.Println("Done. Undo with: agy mcp remove aflow")
	return 0
}

// cmdAskServer is started by an agent CLI, not by people. It finds the
// running session's socket from its argument, the environment, or the
// working directory.
func cmdAskServer(args []string) int {
	socket := ""
	if len(args) > 0 {
		socket = args[0]
	}
	if socket == "" {
		socket = os.Getenv("AFLOW_ASK_SOCKET")
	}
	if socket == "" {
		if cwd, err := os.Getwd(); err == nil {
			socket = ask.Lookup(session.Home(), cwd)
		}
	}
	if err := ask.Serve(os.Stdin, os.Stdout, socket); err != nil {
		return 1
	}
	return 0
}
