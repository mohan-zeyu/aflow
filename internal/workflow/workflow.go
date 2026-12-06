// Package workflow loads and validates aflow workflow files.
//
// A workflow is a YAML file whose name becomes the command. The whole format:
//
//	args: [issue]                 # positional arguments
//	branch: fix/issue-{{ issue }} # optional worktree branch
//	workspace: .                  # optional: "." runs in place, a path puts the worktree there
//	agents: { name: "command template" }
//	steps:
//	  - id: plan                  # optional; names the step's output
//	    agent: claude             # or run: <shell command>, or workflow: <other workflow> [args]
//	    prompt: ...
//	    on_fail: plan             # or { goto: plan, max: 2 }
//	    verdict: true
//	    confirm: true
package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mohan-zeyu/aflow/internal/agents"
)

// NoteVar is the template name that holds the note given with -m for this run.
const NoteVar = "note"

// DefaultMaxLoops is how many times `on_fail: <id>` loops back when no max is given.
const DefaultMaxLoops = 2

var (
	identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	argRe   = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
	tmplRe  = regexp.MustCompile(`\{\{([^{}]*)\}\}`)
)

// Arg is one positional argument of a workflow.
type Arg struct {
	Name       string
	Default    string
	HasDefault bool
}

// OnFail says where to go back to when a step fails, and how many times.
type OnFail struct {
	Goto string
	Max  int
}

// Step is one entry of the steps list: a shell command, an agent call, or
// another workflow.
type Step struct {
	ID       string
	Run      string
	Agent    string
	Prompt   string
	Workflow string // "<workflow> [args...]", as typed after `aflow`
	OnFail   *OnFail
	Verdict  bool
	Confirm  bool
	Timeout  time.Duration

	Index int
	Line  int
}

// Key identifies the step in session state, logs and saved outputs.
func (s *Step) Key() string {
	if s.ID != "" {
		return s.ID
	}
	return fmt.Sprintf("step%d", s.Index+1)
}

// Label is the short name shown in the terminal.
func (s *Step) Label() string {
	if s.ID != "" {
		return s.ID
	}
	if s.Run != "" {
		return OneLine(s.Run, 28)
	}
	if s.Workflow != "" {
		return OneLine(s.Workflow, 28)
	}
	return s.Agent
}

// Who is the second column shown in the terminal: the agent, or the command of a named run step.
func (s *Step) Who() string {
	if s.Agent != "" {
		if s.ID == "" {
			return ""
		}
		return s.Agent
	}
	if s.ID == "" {
		return ""
	}
	if s.Workflow != "" {
		return OneLine(s.Workflow, 28)
	}
	return OneLine(s.Run, 28)
}

// Workflow is a parsed workflow file.
type Workflow struct {
	Name        string
	Path        string
	Description string
	Args        []Arg
	Branch      string
	Workspace   string
	Agents      map[string]string
	Steps       []Step
	UsesNote    bool // some prompt places {{ note }} itself
}

// StepIndex returns the position of the step with the given id, or -1.
func (w *Workflow) StepIndex(id string) int {
	for i := range w.Steps {
		if w.Steps[i].ID == id {
			return i
		}
	}
	return -1
}

// Usage is the one-line command synopsis.
func (w *Workflow) Usage() string { return w.UsageAs(w.Name) }

// UsageAs is the synopsis when the workflow is reached as ref, for example
// services/billing/fix.
func (w *Workflow) UsageAs(ref string) string {
	parts := []string{"aflow", ref}
	for _, a := range w.Args {
		if a.HasDefault {
			parts = append(parts, "["+a.Name+"]")
		} else {
			parts = append(parts, "<"+a.Name+">")
		}
	}
	return strings.Join(parts, " ")
}

// CheckAgents reports the first step that names an agent `known` does not recognise.
func (w *Workflow) CheckAgents(known func(string) bool, names []string) error {
	for i := range w.Steps {
		s := &w.Steps[i]
		if s.Agent != "" && !known(s.Agent) {
			return fmt.Errorf("%s:%d: unknown agent %q (known: %s). Define it under `agents:` as a command template",
				w.Path, s.Line, s.Agent, strings.Join(names, ", "))
		}
	}
	return nil
}

// Load reads a workflow file. The workflow is named after the file.
func Load(path string) (*Workflow, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return Parse(name, path, data)
}

type parser struct{ path string }

func (p *parser) errf(n *yaml.Node, format string, a ...any) error {
	return fmt.Errorf("%s:%d: %s", p.path, n.Line, fmt.Sprintf(format, a...))
}

func (p *parser) str(n *yaml.Node, what string) (string, error) {
	if n.Kind != yaml.ScalarNode {
		return "", p.errf(n, "%s must be text", what)
	}
	return n.Value, nil
}

func (p *parser) boolean(n *yaml.Node, what string) (bool, error) {
	var b bool
	if n.Kind != yaml.ScalarNode || n.Decode(&b) != nil {
		return false, p.errf(n, "%s must be true or false", what)
	}
	return b, nil
}

// Parse parses and validates workflow YAML.
func Parse(name, path string, data []byte) (*Workflow, error) {
	p := &parser{path: path}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		hint := ""
		if strings.Contains(err.Error(), "mapping values are not allowed") {
			hint = ". A value that contains \": \" must be quoted or written as a block (`run: |` then the command on the next line)"
		}
		return nil, fmt.Errorf("%s: %v%s", path, err, hint)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, fmt.Errorf("%s: the file is empty", path)
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, p.errf(root, "a workflow is a mapping with a `steps` list")
	}
	wf := &Workflow{Name: name, Path: path, Agents: map[string]string{}}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		var err error
		switch k.Value {
		case "description":
			wf.Description, err = p.str(v, "description")
		case "branch":
			wf.Branch, err = p.str(v, "branch")
		case "workspace":
			wf.Workspace, err = p.str(v, "workspace")
		case "args":
			err = p.args(v, wf)
		case "agents":
			err = p.agents(v, wf)
		case "steps":
			err = p.steps(v, wf)
		case "name":
			err = p.errf(k, "`name` is not a key: a workflow is named after its file (%q)", name)
		default:
			err = p.errf(k, "unknown key %q (allowed: args, branch, workspace, agents, steps, description)", k.Value)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := p.check(wf, root); err != nil {
		return nil, err
	}
	return wf, nil
}

func (p *parser) args(n *yaml.Node, wf *Workflow) error {
	if n.Kind != yaml.SequenceNode {
		return p.errf(n, "args must be a list, e.g. `args: [issue]`")
	}
	for _, item := range n.Content {
		s, err := p.str(item, "an argument")
		if err != nil {
			return err
		}
		a := Arg{Name: s}
		if name, def, ok := strings.Cut(s, "="); ok {
			a = Arg{Name: name, Default: def, HasDefault: true}
		}
		if !argRe.MatchString(a.Name) {
			return p.errf(item, "argument name %q must be lowercase letters, digits and underscores", a.Name)
		}
		wf.Args = append(wf.Args, a)
	}
	return nil
}

func (p *parser) agents(n *yaml.Node, wf *Workflow) error {
	if n.Kind != yaml.MappingNode {
		return p.errf(n, "agents must map a name to a command template")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		tmpl, err := p.str(v, fmt.Sprintf("agent %q", k.Value))
		if err != nil {
			return p.errf(v, "agent %q must be one command template, e.g. `aider --message {prompt}`", k.Value)
		}
		if strings.TrimSpace(tmpl) == "" {
			return p.errf(v, "agent %q has an empty command", k.Value)
		}
		wf.Agents[k.Value] = tmpl
	}
	return nil
}

func (p *parser) steps(n *yaml.Node, wf *Workflow) error {
	if n.Kind != yaml.SequenceNode {
		return p.errf(n, "steps must be a list")
	}
	for idx, item := range n.Content {
		if item.Kind != yaml.MappingNode {
			return p.errf(item, "step %d must be a mapping with `run:`, `agent:` + `prompt:`, or `workflow:`", idx+1)
		}
		st := Step{Index: idx, Line: item.Line}
		for i := 0; i+1 < len(item.Content); i += 2 {
			k, v := item.Content[i], item.Content[i+1]
			var err error
			switch k.Value {
			case "id":
				st.ID, err = p.str(v, "id")
			case "run":
				st.Run, err = p.str(v, "run")
			case "agent":
				st.Agent, err = p.str(v, "agent")
			case "prompt":
				st.Prompt, err = p.str(v, "prompt")
			case "workflow":
				st.Workflow, err = p.str(v, "workflow")
			case "verdict":
				st.Verdict, err = p.boolean(v, "verdict")
			case "confirm":
				st.Confirm, err = p.boolean(v, "confirm")
			case "timeout":
				var s string
				if s, err = p.str(v, "timeout"); err == nil {
					if st.Timeout, err = time.ParseDuration(s); err != nil || st.Timeout <= 0 {
						err = p.errf(v, "timeout must be a duration such as 90s or 20m")
					}
				}
			case "on_fail":
				st.OnFail, err = p.onFail(v)
			default:
				err = p.errf(k, "unknown step key %q (allowed: id, run, agent, workflow, prompt, on_fail, verdict, confirm, timeout)", k.Value)
			}
			if err != nil {
				return err
			}
		}
		wf.Steps = append(wf.Steps, st)
	}
	return nil
}

func (p *parser) onFail(n *yaml.Node) (*OnFail, error) {
	switch n.Kind {
	case yaml.ScalarNode:
		return &OnFail{Goto: n.Value, Max: DefaultMaxLoops}, nil
	case yaml.MappingNode:
		of := &OnFail{Max: DefaultMaxLoops}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			switch k.Value {
			case "goto":
				of.Goto = v.Value
			case "max":
				m, err := strconv.Atoi(v.Value)
				if err != nil || m < 1 {
					return nil, p.errf(v, "on_fail max must be a whole number of 1 or more")
				}
				of.Max = m
			default:
				return nil, p.errf(k, "unknown on_fail key %q (allowed: goto, max)", k.Value)
			}
		}
		if of.Goto == "" {
			return nil, p.errf(n, "on_fail needs `goto: <step id>`")
		}
		return of, nil
	}
	return nil, p.errf(n, "on_fail must be a step id or { goto: <id>, max: <n> }")
}

func (p *parser) check(wf *Workflow, root *yaml.Node) error {
	if len(wf.Steps) == 0 {
		return p.errf(root, "a workflow needs at least one step under `steps:`")
	}
	stepErr := func(s *Step, format string, a ...any) error {
		return fmt.Errorf("%s:%d: step %d: %s", p.path, s.Line, s.Index+1, fmt.Sprintf(format, a...))
	}
	args := map[string]bool{}
	for _, a := range wf.Args {
		if args[a.Name] {
			return p.errf(root, "argument %q is listed twice", a.Name)
		}
		if a.Name == NoteVar {
			return p.errf(root, "an argument cannot be called %q: {{ note }} is the note given with -m", NoteVar)
		}
		args[a.Name] = true
	}
	ids := map[string]int{}
	for i := range wf.Steps {
		s := &wf.Steps[i]
		if s.ID == "" {
			continue
		}
		if !identRe.MatchString(s.ID) {
			return stepErr(s, "id %q must be letters, digits and underscores", s.ID)
		}
		if args[s.ID] {
			return stepErr(s, "id %q is also an argument name; rename one of them", s.ID)
		}
		if s.ID == NoteVar {
			return stepErr(s, "a step cannot be called %q: {{ note }} is the note given with -m", NoteVar)
		}
		if _, dup := ids[s.ID]; dup {
			return stepErr(s, "id %q is used twice", s.ID)
		}
		ids[s.ID] = i
	}
	for _, field := range []struct{ name, text string }{{"branch", wf.Branch}, {"workspace", wf.Workspace}} {
		for _, name := range refs(field.text) {
			if !args[name] {
				return p.errf(root, "%s uses {{ %s }}, which is not an argument", field.name, name)
			}
		}
	}
	for i := range wf.Steps {
		s := &wf.Steps[i]
		hasRun, hasAgent, hasWorkflow := strings.TrimSpace(s.Run) != "", s.Agent != "", strings.TrimSpace(s.Workflow) != ""
		kinds := 0
		for _, has := range []bool{hasRun, hasAgent, hasWorkflow} {
			if has {
				kinds++
			}
		}
		switch {
		case hasRun && hasAgent && !hasWorkflow:
			return stepErr(s, "has both `run:` and `agent:`; pick one")
		case kinds > 1:
			return stepErr(s, "has more than one of `run:`, `agent:` and `workflow:`; pick one")
		case kinds == 0:
			return stepErr(s, "needs `run:` (a shell command), `agent:` + `prompt:`, or `workflow:` (another workflow)")
		case hasAgent && strings.TrimSpace(s.Prompt) == "":
			return stepErr(s, "agent %q needs a `prompt:`", s.Agent)
		case !hasAgent && s.Prompt != "":
			return stepErr(s, "`prompt:` only applies to agent steps")
		case hasRun && s.Verdict:
			return stepErr(s, "`verdict:` only applies to agent steps; a run step fails on a non-zero exit code")
		case hasWorkflow && s.Verdict:
			return stepErr(s, "`verdict:` only applies to agent steps; a workflow step fails when that workflow fails")
		case hasWorkflow && s.Timeout > 0:
			return stepErr(s, "`timeout:` does not apply to a workflow step; put it on the steps inside that workflow")
		}
		if s.OnFail != nil {
			j, ok := ids[s.OnFail.Goto]
			if !ok {
				return stepErr(s, "on_fail points to %q, which is not a step id", s.OnFail.Goto)
			}
			if j >= i {
				return stepErr(s, "on_fail must point to an earlier step, and %q is not", s.OnFail.Goto)
			}
			if hasAgent && !s.Verdict {
				return stepErr(s, "on_fail on an agent step needs `verdict: true`, so the agent can report a failure")
			}
		}
		if hasRun {
			for _, name := range refs(s.Run) {
				if _, isStep := ids[name]; args[name] || isStep || name == NoteVar {
					hint := "$" + name
					if isStep {
						hint = "\"$AFLOW_OUTPUTS/" + name + "\" (a file)"
					} else if name == NoteVar {
						hint = "$AFLOW_NOTE"
					}
					return stepErr(s, "{{ %s }} does not work in `run:`; use %s", name, hint)
				}
			}
			continue
		}
		text, what := s.Prompt, "prompt"
		if hasWorkflow {
			text, what = s.Workflow, "workflow"
			toks, err := callTokens(s.Workflow)
			if err != nil || len(toks) == 0 {
				return stepErr(s, "`workflow:` must be a workflow name followed by its arguments, e.g. `workflow: services/billing/fix {{ issue }}`")
			}
		}
		for _, name := range refs(text) {
			if name == NoteVar {
				wf.UsesNote = wf.UsesNote || hasAgent
				continue
			}
			if args[name] {
				continue
			}
			j, ok := ids[name]
			switch {
			case !ok:
				return stepErr(s, "%s uses {{ %s }}, which is neither an argument nor a step id", what, name)
			case j == i:
				return stepErr(s, "%s uses its own output {{ %s }}", what, name)
			case j > i:
				return stepErr(s, "%s uses {{ %s }}, but that step runs later", what, name)
			}
		}
	}
	return nil
}

// Call splits a workflow step into the workflow it names and its arguments,
// filling in {{ name }} values after the split so they can never add or
// remove arguments.
func (s *Step) Call(vars map[string]string) (ref string, args []string) {
	toks, _ := callTokens(s.Workflow)
	for i := range toks {
		toks[i] = Render(toks[i], vars)
	}
	if len(toks) == 0 {
		return "", nil
	}
	return strings.TrimSpace(toks[0]), toks[1:]
}

// callTokens splits "<workflow> [args...]" like a command line. The spaces
// inside {{ name }} are removed first so a placeholder stays in one piece.
func callTokens(text string) ([]string, error) {
	return agents.Split(tmplRe.ReplaceAllStringFunc(text, func(m string) string {
		if name := strings.TrimSpace(m[2 : len(m)-2]); identRe.MatchString(name) {
			return "{{" + name + "}}"
		}
		return m
	}))
}

// StaticCall reports the workflow a step names when that name does not
// depend on a value known only at run time, plus how many arguments it passes.
func (s *Step) StaticCall() (ref string, nargs int, ok bool) {
	toks, _ := callTokens(s.Workflow)
	if len(toks) == 0 || len(refs(toks[0])) > 0 {
		return "", 0, false
	}
	return toks[0], len(toks) - 1, true
}

// refs returns the identifiers used as {{ name }} in text. Anything else in
// braces (for example {{.State}}) is left alone.
func refs(text string) []string {
	var out []string
	for _, m := range tmplRe.FindAllStringSubmatch(text, -1) {
		if name := strings.TrimSpace(m[1]); identRe.MatchString(name) {
			out = append(out, name)
		}
	}
	return out
}

// Render replaces {{ name }} with vars[name] in one pass; inserted text is never re-expanded.
func Render(text string, vars map[string]string) string {
	return tmplRe.ReplaceAllStringFunc(text, func(m string) string {
		if v, ok := vars[strings.TrimSpace(m[2:len(m)-2])]; ok {
			return v
		}
		return m
	})
}

// BindArgs matches positional values to the workflow's arguments.
func BindArgs(wf *Workflow, values []string) (map[string]string, error) {
	if len(values) > len(wf.Args) {
		return nil, fmt.Errorf("too many arguments (usage: %s)", wf.Usage())
	}
	out := map[string]string{}
	for i, a := range wf.Args {
		switch {
		case i < len(values):
			out[a.Name] = values[i]
		case a.HasDefault:
			out[a.Name] = a.Default
		default:
			return nil, fmt.Errorf("missing argument <%s> (usage: %s)", a.Name, wf.Usage())
		}
	}
	return out, nil
}

// OneLine squeezes text onto one line of at most max characters.
func OneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}
