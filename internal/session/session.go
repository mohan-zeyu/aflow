// Package session manages one run's folder under ~/.aflow/sessions/<id>/:
// its saved state, a copy of the workflow, step outputs, logs, and (usually)
// a git worktree where the steps run.
package session

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Session statuses.
const (
	Running     = "running"
	Paused      = "paused"
	Failed      = "failed"
	Interrupted = "interrupted"
	Completed   = "completed"
)

// ErrDirty means a worktree still has uncommitted changes.
var ErrDirty = errors.New("the worktree has uncommitted changes")

// Feedback is the output of a failed step, handed to the step the run loops back to.
type Feedback struct {
	From string `json:"from"`
	Text string `json:"text"`
}

// Frame is the progress of one workflow within a run. A workflow step that
// is in progress holds the called workflow's frame in Child, so a run can be
// resumed at any depth.
type Frame struct {
	Name        string            `json:"name"`
	Source      string            `json:"source"` // the workflow file it was read from
	File        string            `json:"file"`   // its copy inside the session folder
	Rel         string            `json:"rel"`    // folder inside the workspace where its steps run
	Owner       string            `json:"owner"`  // folder in the original checkout that names resolve from
	Args        map[string]string `json:"args"`
	Step        int               `json:"step"`         // index of the next step to run
	StepRunning bool              `json:"step_running"` // that step had started when the state was saved
	Fails       map[string]int    `json:"fails"`        // loop-backs used, per failing step
	Attempts    map[string]int    `json:"attempts"`     // times each step was started, for log names
	Feedback    *Feedback         `json:"feedback,omitempty"`
	Child       *Frame            `json:"child,omitempty"`
}

func (f *Frame) init() {
	if f == nil {
		return
	}
	if f.Args == nil {
		f.Args = map[string]string{}
	}
	if f.Fails == nil {
		f.Fails = map[string]int{}
	}
	if f.Attempts == nil {
		f.Attempts = map[string]int{}
	}
	f.Child.init()
}

// NewFrame returns an empty frame for a workflow about to start.
func NewFrame(name, source, file, rel, owner string, args map[string]string) *Frame {
	f := &Frame{Name: name, Source: source, File: file, Rel: rel, Owner: owner, Args: args}
	f.init()
	return f
}

// State is everything needed to continue a run later.
type State struct {
	ID         string    `json:"id"`
	Workflow   string    `json:"workflow"`
	Origin     string    `json:"origin"`              // project root in the checkout the run was started from
	RepoRoot   string    `json:"repo_root,omitempty"` // git repository the worktree belongs to
	Workspace  string    `json:"workspace"`           // the copy of the project the steps work in
	Worktree   bool      `json:"worktree"`
	Branch     string    `json:"branch,omitempty"`
	Note       string    `json:"note,omitempty"` // text given with -m
	Status     string    `json:"status"`
	Frame      *Frame    `json:"frame"`
	Loops      int       `json:"loops"`
	AgentCalls int       `json:"agent_calls"`
	PID        int       `json:"pid"`
	Created    time.Time `json:"created"`
	Updated    time.Time `json:"updated"`

	dir string
}

// SnapshotChild copies a called workflow into the session folder the first
// time it is used, so a resumed run sees the same steps. It returns the copy's
// name inside the session folder and its contents.
func (s *State) SnapshotChild(source string) (file string, data []byte, err error) {
	sum := sha256.Sum256([]byte(source))
	file = filepath.Join("workflows", hex.EncodeToString(sum[:6])+"-"+filepath.Base(source))
	full := filepath.Join(s.dir, file)
	if data, err = os.ReadFile(full); err == nil {
		return file, data, nil
	}
	if data, err = os.ReadFile(source); err != nil {
		return "", nil, err
	}
	if err = os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return "", nil, err
	}
	return file, data, os.WriteFile(full, data, 0o644)
}

// Dir is the session folder.
func (s *State) Dir() string { return s.dir }

// WorkflowFile is the copy of the workflow taken when the run started.
func (s *State) WorkflowFile() string { return filepath.Join(s.dir, "workflow.yaml") }

// OutputsDir holds each step's final text, one file per step.
func (s *State) OutputsDir() string { return filepath.Join(s.dir, "outputs") }

// LogsDir holds one log per step attempt.
func (s *State) LogsDir() string { return filepath.Join(s.dir, "logs") }

// Short is the id's last part, enough to name the session on the command line.
func (s *State) Short() string { return s.ID[strings.LastIndex(s.ID, "-")+1:] }

// Save writes state.json atomically.
func (s *State) Save() error {
	s.Updated = time.Now()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "state.json.tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(s.dir, "state.json"))
}

// Alive reports whether the process that last ran this session still exists.
func (s *State) Alive() bool {
	if s.PID <= 0 {
		return false
	}
	return syscall.Kill(s.PID, 0) == nil
}

// Dirty reports whether the workspace has uncommitted changes.
func (s *State) Dirty() bool {
	if _, err := os.Stat(s.Workspace); err != nil {
		return false
	}
	out, err := Git(s.Workspace, "status", "--porcelain")
	return err == nil && strings.TrimSpace(out) != ""
}

// Home is the aflow data folder: $AFLOW_HOME or ~/.aflow.
func Home() string {
	if h := os.Getenv("AFLOW_HOME"); h != "" {
		if abs, err := filepath.Abs(h); err == nil {
			return abs
		}
		return h
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".aflow")
}

// Load reads a session folder.
func Load(dir string) (*State, error) {
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		return nil, err
	}
	s := &State{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %v", dir, err)
	}
	s.dir = dir
	if s.Frame == nil {
		return nil, fmt.Errorf("%s: this session was written by an older aflow and cannot be read", dir)
	}
	s.Frame.init()
	return s, nil
}

// List returns all sessions, newest first.
func List(home string) []*State {
	entries, _ := os.ReadDir(filepath.Join(home, "sessions"))
	var out []*State
	for _, e := range entries {
		if s, err := Load(filepath.Join(home, "sessions", e.Name())); err == nil {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out
}

// Find resolves a full id, or a unique ending or beginning of one.
func Find(home, ref string) (*State, error) {
	all := List(home)
	for _, match := range []func(id string) bool{
		func(id string) bool { return id == ref },
		func(id string) bool { return strings.HasSuffix(id, ref) },
		func(id string) bool { return strings.HasPrefix(id, ref) },
	} {
		var hits []*State
		for _, s := range all {
			if match(s.ID) {
				hits = append(hits, s)
			}
		}
		if len(hits) == 1 {
			return hits[0], nil
		}
		if len(hits) > 1 {
			ids := make([]string, len(hits))
			for i, h := range hits {
				ids[i] = h.ID
			}
			return nil, fmt.Errorf("%q matches several sessions: %s", ref, strings.Join(ids, ", "))
		}
	}
	return nil, fmt.Errorf("no session matches %q (see `aflow sessions`)", ref)
}

// Git runs a git command in dir and returns its trimmed stdout.
func Git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	return strings.TrimSpace(string(out)), nil
}

// CreateOpts describe a new session.
type CreateOpts struct {
	Home, Cwd    string
	Origin       string // project root that Cwd belongs to
	Rel          string // folder, relative to the project root, where the workflow's steps run
	Owner        string // folder that workflow names resolve from
	Name         string // workflow name
	Source       string // workflow file
	WorkflowData []byte
	Args         map[string]string
	Note         string
	Workspace    string // "" = worktree in the session folder, "." = work in the project itself, else a path for the worktree
	Branch       string // "" = aflow/<name>-<id>
}

var (
	slugRe   = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	branchRe = regexp.MustCompile(`[^A-Za-z0-9._/-]+`)
)

// Create makes the session folder and its workspace. notices are things worth
// telling the user (for example a branch name that had to change).
func Create(o CreateOpts) (st *State, notices []string, err error) {
	rnd := make([]byte, 2)
	rand.Read(rnd)
	short := hex.EncodeToString(rnd)
	slug := strings.Trim(slugRe.ReplaceAllString(o.Name, "-"), "-")
	id := fmt.Sprintf("%s-%s-%s", time.Now().Format("20060102-150405"), slug, short)
	dir := filepath.Join(o.Home, "sessions", id)
	for _, d := range []string{"outputs", "logs"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return nil, nil, err
		}
	}
	defer func() {
		if err != nil {
			os.RemoveAll(dir)
		}
	}()

	st = &State{
		ID: id, Workflow: o.Name, Origin: o.Origin, Note: o.Note, Status: Running, Created: time.Now(), dir: dir,
		Frame: NewFrame(o.Name, o.Source, "workflow.yaml", o.Rel, o.Owner, o.Args),
	}
	if err := os.WriteFile(st.WorkflowFile(), o.WorkflowData, 0o644); err != nil {
		return nil, nil, err
	}

	if o.Workspace == "." {
		st.Workspace = o.Origin
		if o.Branch != "" {
			notices = append(notices, "`branch` is ignored because the workflow works in the project itself, not a worktree")
		}
		return st, notices, st.Save()
	}

	root, gitErr := Git(o.Cwd, "rev-parse", "--show-toplevel")
	if gitErr != nil {
		return nil, nil, fmt.Errorf("%s is not inside a git repository, so no worktree can be made. Add `workspace: .` to the workflow (or pass --workspace .) to run in this folder", o.Cwd)
	}
	if _, err := Git(root, "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, nil, fmt.Errorf("the repository has no commits yet; make one commit first, or run in place with --workspace")
	}

	target := filepath.Join(dir, "worktree")
	if o.Workspace != "" {
		target = o.Workspace
		if home, _ := os.UserHomeDir(); target == "~" || strings.HasPrefix(target, "~/") {
			target = filepath.Join(home, strings.TrimPrefix(target, "~"))
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(o.Cwd, target)
		}
		if entries, statErr := os.ReadDir(target); statErr == nil && len(entries) > 0 {
			return nil, nil, fmt.Errorf("workspace %s already exists and is not empty; aflow will not overwrite it", target)
		} else if statErr != nil && !os.IsNotExist(statErr) {
			return nil, nil, fmt.Errorf("workspace %s: %v", target, statErr)
		}
	}

	branch := strings.Trim(branchRe.ReplaceAllString(o.Branch, "-"), "-/")
	if branch == "" {
		branch = "aflow/" + slug + "-" + short
	}
	if _, err := Git(root, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		taken := branch
		branch += "-" + short
		notices = append(notices, fmt.Sprintf("branch %s already exists; using %s", taken, branch))
	}
	if _, err := Git(root, "worktree", "add", "-b", branch, target, "HEAD"); err != nil {
		return nil, nil, fmt.Errorf("could not create the worktree: %v", err)
	}
	st.RepoRoot, st.Workspace, st.Worktree, st.Branch = root, target, true, branch
	return st, notices, st.Save()
}

// Clean removes a session's worktree and folder. The branch is kept.
func Clean(s *State, force bool) error {
	if s.Status == Running && s.Alive() {
		return errors.New("the session is still running")
	}
	if s.Worktree {
		if !force && s.Dirty() {
			return ErrDirty
		}
		if _, err := os.Stat(s.RepoRoot); err == nil {
			if _, err := os.Stat(s.Workspace); err == nil {
				if _, err := Git(s.RepoRoot, "worktree", "remove", "--force", s.Workspace); err != nil {
					return fmt.Errorf("could not remove the worktree: %v", err)
				}
			}
			Git(s.RepoRoot, "worktree", "prune")
		}
	}
	return os.RemoveAll(s.dir)
}
