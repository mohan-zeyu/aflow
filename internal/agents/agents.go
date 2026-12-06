// Package agents turns named command templates into commands to run.
package agents

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

//go:embed agents.yaml
var builtin []byte

// Registry holds every known agent template and where it came from.
type Registry struct {
	tmpl map[string]string
	from map[string]string
}

// Load merges the built-in agents, ~/.aflow/agents.yaml and a workflow's own
// `agents:`; later sources win.
func Load(home string, fromWorkflow map[string]string) (*Registry, error) {
	r := &Registry{tmpl: map[string]string{}, from: map[string]string{}}
	if err := r.addYAML(builtin, "built-in"); err != nil {
		return nil, err
	}
	userFile := filepath.Join(home, "agents.yaml")
	if data, err := os.ReadFile(userFile); err == nil {
		if err := r.addYAML(data, userFile); err != nil {
			return nil, err
		}
	}
	for name, tmpl := range fromWorkflow {
		if err := r.add(name, tmpl, "workflow"); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *Registry) addYAML(data []byte, from string) error {
	var m map[string]string
	if err := yaml.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("%s: each agent must be `name: command template` (%v)", from, err)
	}
	for name, tmpl := range m {
		if err := r.add(name, tmpl, from); err != nil {
			return err
		}
	}
	return nil
}

func (r *Registry) add(name, tmpl, from string) error {
	toks, err := Split(tmpl)
	if err != nil {
		return fmt.Errorf("agent %q (%s): %v", name, from, err)
	}
	if len(toks) == 0 {
		return fmt.Errorf("agent %q (%s): the command is empty", name, from)
	}
	r.tmpl[name], r.from[name] = tmpl, from
	return nil
}

// Has reports whether an agent with this name exists.
func (r *Registry) Has(name string) bool { _, ok := r.tmpl[name]; return ok }

// Get returns an agent's command template.
func (r *Registry) Get(name string) string { return r.tmpl[name] }

// Names lists all agents, sorted.
func (r *Registry) Names() []string {
	out := make([]string, 0, len(r.tmpl))
	for n := range r.tmpl {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Vars are the values substituted into a template.
type Vars struct {
	Prompt, PromptFile, Out, Ask, AskSocket, Aflow string
}

// Built is a ready-to-run agent command.
type Built struct {
	Argv    []string
	Stdin   string // the prompt, when the template has no {prompt} or {prompt_file}
	UsesOut bool   // the final message is read from Vars.Out
}

// Build splits the template into arguments and then fills in the
// placeholders, so no value can ever change how the command is split.
func Build(tmpl string, v Vars) (*Built, error) {
	toks, err := Split(tmpl)
	if err != nil {
		return nil, err
	}
	if len(toks) == 0 {
		return nil, fmt.Errorf("the command is empty")
	}
	rep := strings.NewReplacer(
		"{prompt_file}", v.PromptFile, "{prompt}", v.Prompt, "{out}", v.Out,
		"{ask_socket}", v.AskSocket, "{ask}", v.Ask, "{aflow}", v.Aflow)
	b := &Built{}
	hasPrompt := false
	for _, t := range toks {
		if strings.Contains(t, "{prompt}") || strings.Contains(t, "{prompt_file}") {
			hasPrompt = true
		}
		if strings.Contains(t, "{out}") {
			b.UsesOut = true
		}
		b.Argv = append(b.Argv, rep.Replace(t))
	}
	if !hasPrompt {
		b.Stdin = v.Prompt
	}
	return b, nil
}

// Split breaks a command line into arguments using shell-like quoting:
// single quotes are literal, double quotes allow backslash escapes.
func Split(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	inTok, esc := false, false
	quote := rune(0)
	for _, r := range s {
		switch {
		case esc:
			cur.WriteRune(r)
			esc = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				esc = true
			default:
				cur.WriteRune(r)
			}
		case r == '\\':
			esc, inTok = true, true
		case r == '\'' || r == '"':
			quote, inTok = r, true
		case unicode.IsSpace(r):
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteRune(r)
			inTok = true
		}
	}
	if quote != 0 || esc {
		return nil, fmt.Errorf("unclosed quote in command template: %s", s)
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out, nil
}

// Quote renders an argument list as a copy-pastable shell command.
func Quote(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a != "" && strings.IndexFunc(a, func(r rune) bool {
			return !(unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_./=:@,+{}", r))
		}) < 0 {
			parts[i] = a
		} else {
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}
