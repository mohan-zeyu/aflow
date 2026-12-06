package workflow

// Where workflows live and how a name finds one.
//
// Any folder can carry its own workflows in <folder>/.aflow/workflows/, the
// same way it can carry a CLAUDE.md. A workflow belongs to that folder and
// runs there. Names resolve like this:
//
//   - "fix"                   nearest first: the current folder, its parents up
//                             to the project root, then ~/.aflow/workflows
//   - "services/billing/fix"  the workflow "fix" of the folder services/billing,
//                             relative to the current folder or the project root

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

var extensions = []string{".yaml", ".yml"}

func isDir(path string) bool  { st, err := os.Stat(path); return err == nil && st.IsDir() }
func isFile(path string) bool { st, err := os.Stat(path); return err == nil && !st.IsDir() }

// Root is the top folder of the project cwd belongs to: the nearest folder at
// or above it that contains .git, else cwd itself.
func Root(cwd string) string {
	for dir := cwd; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return cwd
		}
	}
}

// OwnerDir returns the folder a workflow file belongs to: X for
// X/.aflow/workflows/name.yaml.
func OwnerDir(path string) (string, bool) {
	wdir := filepath.Dir(path)
	if filepath.Base(wdir) != "workflows" || filepath.Base(filepath.Dir(wdir)) != ".aflow" {
		return "", false
	}
	return filepath.Dir(filepath.Dir(wdir)), true
}

// in returns the file of workflow `name` owned by dir, or "".
func in(dir, name, home string) string {
	if filepath.Join(dir, ".aflow") == home {
		return "" // the global folder is not a project folder
	}
	for _, ext := range extensions {
		if p := filepath.Join(dir, ".aflow", "workflows", name+ext); isFile(p) {
			return p
		}
	}
	return ""
}

// layers lists from, then its parents up to and including root. When from is
// not inside root it is the only layer.
func layers(from, root string) []string {
	rel, err := filepath.Rel(root, from)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return []string{from}
	}
	var out []string
	for dir := from; ; dir = filepath.Dir(dir) {
		out = append(out, dir)
		if dir == root || dir == filepath.Dir(dir) {
			return out
		}
	}
}

// Find resolves a workflow name as seen from the folder `from` inside the
// project `root`.
func Find(ref, from, root, home string) (string, error) {
	ref = strings.Trim(strings.TrimSpace(ref), "/")
	if ref == "" {
		return "", fmt.Errorf("the workflow name is empty")
	}
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		dir, name := filepath.FromSlash(ref[:i]), ref[i+1:]
		bases := []string{from}
		if root != from {
			bases = append(bases, root)
		}
		for _, base := range bases {
			if p := in(filepath.Join(base, dir), name, home); p != "" {
				return p, nil
			}
		}
		return "", fmt.Errorf("no workflow %q: expected %s under %s",
			ref, filepath.Join(dir, ".aflow", "workflows", name+".yaml"), root)
	}
	for _, dir := range layers(from, root) {
		if p := in(dir, ref, home); p != "" {
			return p, nil
		}
	}
	for _, ext := range extensions {
		if p := filepath.Join(home, "workflows", ref+ext); isFile(p) {
			return p, nil
		}
	}
	return "", fmt.Errorf("no workflow named %q here, in a parent folder, or in %s. Run `aflow list` to see what is available",
		ref, filepath.Join(home, "workflows"))
}

// Resolve is Find for the command line, where a name ending in .yaml is a file path.
func Resolve(ref, cwd, root, home string) (string, error) {
	if strings.HasSuffix(ref, ".yaml") || strings.HasSuffix(ref, ".yml") {
		path := ref
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		if !isFile(path) {
			return "", fmt.Errorf("workflow file %s not found", ref)
		}
		return path, nil
	}
	return Find(ref, cwd, root, home)
}

// Entry is one workflow that can be run from a given folder.
type Entry struct {
	Ref  string // what to type after `aflow`
	Path string
	From string // "", or a short description of where it lives
}

func filesIn(dir string) []string {
	var out []string
	for _, ext := range extensions {
		m, _ := filepath.Glob(filepath.Join(dir, "*"+ext))
		out = append(out, m...)
	}
	sort.Strings(out)
	return out
}

func stem(path string) string { return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)) }

// List returns every workflow runnable from cwd: by plain name for the
// current folder, its parents and the global folder (nearest wins), and by
// path for the other folders of the project.
func List(cwd, root, home string) []Entry {
	var out []Entry
	byName := map[string]bool{}
	listed := map[string]bool{}
	add := func(dir, from string) {
		for _, f := range filesIn(dir) {
			if name := stem(f); !byName[name] {
				byName[name] = true
				listed[f] = true
				out = append(out, Entry{Ref: name, Path: f, From: from})
			}
		}
	}
	for _, dir := range layers(cwd, root) {
		if filepath.Join(dir, ".aflow") == home {
			continue
		}
		from := ""
		if dir != cwd {
			if rel, err := filepath.Rel(root, dir); err == nil && rel != "." {
				from = "from " + filepath.ToSlash(rel) + "/"
			} else {
				from = "from the project root"
			}
		}
		add(filepath.Join(dir, ".aflow", "workflows"), from)
	}
	add(filepath.Join(home, "workflows"), "global")

	var rest []Entry
	for _, f := range Tree(root, home) {
		owner, ok := OwnerDir(f)
		if !ok || listed[f] {
			continue
		}
		rel, err := filepath.Rel(root, owner)
		if err != nil || rel == "." {
			continue // shadowed by a nearer workflow of the same name
		}
		rest = append(rest, Entry{Ref: filepath.ToSlash(rel) + "/" + stem(f), Path: f})
	}
	sort.Slice(rest, func(i, j int) bool { return rest[i].Ref < rest[j].Ref })
	return append(out, rest...)
}

// Tree lists every workflow file under root. In a git repository it asks git,
// which is fast and skips ignored folders; otherwise it walks the folders.
func Tree(root, home string) []string {
	var out []string
	keep := func(path string) {
		if owner, ok := OwnerDir(path); ok && filepath.Join(owner, ".aflow") != home {
			out = append(out, path)
		}
	}
	cmd := exec.Command("git", "ls-files", "-co", "--exclude-standard", "--",
		":(glob)**/.aflow/workflows/*.yaml", ":(glob)**/.aflow/workflows/*.yml")
	cmd.Dir = root
	if data, err := cmd.Output(); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line != "" {
				keep(filepath.Join(root, filepath.FromSlash(line)))
			}
		}
		sort.Strings(out)
		return out
	}
	depth := strings.Count(root, string(filepath.Separator))
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			skip := path != root && (name == "node_modules" || name == "vendor" || (strings.HasPrefix(name, ".") && name != ".aflow"))
			if skip || strings.Count(path, string(filepath.Separator))-depth > 8 {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); ext == ".yaml" || ext == ".yml" {
			keep(path)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// ProjectDir is where `aflow --create --local` saves: the workflows folder
// at the top of the project.
func ProjectDir(cwd, home string) string {
	return filepath.Join(Root(cwd), ".aflow", "workflows")
}
