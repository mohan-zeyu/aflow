package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"golang.org/x/term"

	"github.com/mohan-zeyu/aflow/internal/agents"
	"github.com/mohan-zeyu/aflow/internal/workflow"
)

//go:embed template.yaml
var workflowTemplate string

// agentSkill is the guide that teaches a coding agent to write workflows. It
// is the same file that ships as a Claude Code skill.
//
//go:embed skills/aflow/SKILL.md
var agentSkill string

// cmdGuide prints the guide: as plain instructions any agent can read, or
// with its header so the output can be saved as a SKILL.md.
func cmdGuide(f flags) int {
	text := agentSkill
	if !f.skill && strings.HasPrefix(text, "---\n") {
		if end := strings.Index(text[4:], "\n---\n"); end >= 0 {
			text = strings.TrimLeft(text[4+end+5:], "\n")
		}
	}
	fmt.Print(text)
	return 0
}

var (
	workflowNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	reservedNames  = map[string]bool{
		"help": true, "version": true, "list": true, "sessions": true, "setup": true,
		"validate": true, "resume": true, "clean": true, "run": true, "ask-server": true, "guide": true,
	}
)

// isInteractive reports whether someone can answer questions at the terminal.
func isInteractive() bool {
	if os.Getenv("AFLOW_FORCE_INTERACTIVE") == "1" { // lets tests answer prompts through a pipe
		return true
	}
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

func tildePath(path string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + path[len(home):]
	}
	return path
}

// cmdCreate writes a template workflow, opens it in the user's editor, and
// keeps it only if they changed it.
func cmdCreate(pos []string, cwd, home string, f flags) int {
	if len(pos) > 1 {
		return fail(exitUsage, errors.New("usage: aflow --create <name> [--here | --local | --global]"))
	}
	chosen := 0
	for _, set := range []bool{f.here, f.local, f.global} {
		if set {
			chosen++
		}
	}
	if chosen > 1 {
		return fail(exitUsage, errors.New("pick one of --here, --local and --global"))
	}
	interactive := isInteractive()
	ask := func(prompt string) string {
		fmt.Print(prompt)
		line, _ := stdin.ReadString('\n')
		return strings.TrimSpace(line)
	}

	name := ""
	switch {
	case len(pos) == 1:
		name = pos[0]
	case interactive:
		name = ask("Workflow name (this becomes the command, e.g. fix_issue): ")
	default:
		return fail(exitUsage, errors.New("usage: aflow --create <name> [--here | --local | --global]"))
	}
	name = strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")
	switch {
	case !workflowNameRe.MatchString(name):
		return fail(exitUsage, fmt.Errorf("%q is not a usable name: use letters, digits, - and _", name))
	case reservedNames[name]:
		return fail(exitUsage, fmt.Errorf("%q is an aflow command, so a workflow cannot have that name", name))
	}

	// Three places a workflow can live; --here and --local coincide at the
	// top of a project.
	hereDir := filepath.Join(cwd, ".aflow", "workflows")
	localDir, globalDir := workflow.ProjectDir(cwd, home), filepath.Join(home, "workflows")
	if filepath.Join(cwd, ".aflow") == home {
		hereDir = globalDir
	}
	type place struct{ label, dir, words string }
	places := []place{}
	if hereDir != localDir && hereDir != globalDir {
		places = append(places, place{"this folder ", hereDir, "h here folder"})
	}
	if localDir != globalDir {
		places = append(places, place{"this project", localDir, "l local p project"})
	}
	places = append(places, place{"everywhere  ", globalDir, "g global e everywhere"})

	dir := ""
	switch {
	case f.here:
		dir = hereDir
	case f.local:
		dir = localDir
	case f.global:
		dir = globalDir
	case len(places) == 1:
		dir = globalDir
	case interactive:
		fmt.Printf("Where should %q be available?\n", name)
		for i, p := range places {
			fmt.Printf("  %d) %s   %s\n", i+1, p.label, tildePath(p.dir))
		}
		answer := strings.ToLower(ask("  > "))
		for i, p := range places {
			if answer == fmt.Sprint(i+1) || (answer != "" && strings.Contains(" "+p.words+" ", " "+answer+" ")) {
				dir = p.dir
			}
		}
		if dir == "" {
			return fail(exitUsage, errors.New("no location chosen; nothing was created"))
		}
	default:
		return fail(exitUsage, fmt.Errorf("say where it should live: --here (%s), --local (%s) or --global (%s)",
			tildePath(hereDir), tildePath(localDir), tildePath(globalDir)))
	}
	global := dir == globalDir

	path := filepath.Join(dir, name+".yaml")
	for _, ext := range []string{".yaml", ".yml"} {
		if existing := filepath.Join(dir, name+ext); fileExists(existing) {
			return fail(1, fmt.Errorf("%s already exists; edit that file instead", tildePath(existing)))
		}
	}
	template := strings.ReplaceAll(workflowTemplate, "__NAME__", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(1, err)
	}
	if err := os.WriteFile(path, []byte(template), 0o644); err != nil {
		return fail(1, err)
	}

	if err := openEditor(path); err != nil {
		fmt.Fprintf(os.Stderr, "aflow: %v\n", err)
		fmt.Fprintf(os.Stderr, "The template was left at %s; edit it with any editor, then run `aflow validate %s`.\n", tildePath(path), name)
		return 1
	}

	edited, err := os.ReadFile(path)
	if err != nil {
		return fail(1, err)
	}
	if string(edited) == template {
		os.Remove(path)
		fmt.Println("Nothing was changed, so no workflow was created.")
		return 1
	}
	wf, _, err := load(path, name, home)
	if err != nil {
		fmt.Fprintln(os.Stderr, "aflow:", err)
		fmt.Fprintf(os.Stderr, "The file was kept at %s. Fix it, then check it with `aflow validate %s`.\n", tildePath(path), name)
		return exitUsage
	}
	fmt.Printf("Created %s\nRun it with: %s\n", tildePath(path), wf.Usage())
	if found, err := workflow.Find(name, cwd, workflow.Root(cwd), home); global && err == nil && found != path {
		fmt.Printf("note: %s has the same name and is nearer, so it wins when you run %q from here.\n", tildePath(found), name)
	}
	return 0
}

// openEditor opens a file in the user's editor ($VISUAL, then $EDITOR, then
// vi) and waits for them to quit.
func openEditor(path string) error {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	argv, err := agents.Split(editor)
	if err != nil || len(argv) == 0 {
		argv = []string{"vi"}
	}
	cmd := exec.Command(argv[0], append(argv[1:], path)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("the editor (%s) did not finish cleanly: %v", editor, err)
	}
	return nil
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}
