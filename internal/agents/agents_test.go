package agents

import (
	"reflect"
	"testing"
)

func TestSplit(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{`claude -p {prompt} --mode auto`, []string{"claude", "-p", "{prompt}", "--mode", "auto"}},
		{`tool -c 'a.b=["x","{ask_socket}"]' {prompt}`, []string{"tool", "-c", `a.b=["x","{ask_socket}"]`, "{prompt}"}},
		{`tool "two words" a\ b ''`, []string{"tool", "two words", "a b", ""}},
		{"  spaced \t out\n", []string{"spaced", "out"}},
	}
	for _, c := range cases {
		got, err := Split(c.in)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("Split(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	if _, err := Split(`tool 'unclosed`); err == nil {
		t.Error("an unclosed quote must be an error")
	}
}

func TestBuildNeverSplitsValues(t *testing.T) {
	prompt := "it's a \"prompt\" with spaces; $(rm -rf /) {out} and\nnewlines"
	b, err := Build(`tool -p {prompt} --out={out}`, Vars{Prompt: prompt, Out: "/tmp/reply file"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"tool", "-p", prompt, "--out=/tmp/reply file"}
	if !reflect.DeepEqual(b.Argv, want) || b.Stdin != "" || !b.UsesOut {
		t.Fatalf("Build = %+v", b)
	}
}

func TestBuildSendsPromptOnStdinWhenNoPlaceholder(t *testing.T) {
	b, err := Build(`tool run`, Vars{Prompt: "hello"})
	if err != nil || b.Stdin != "hello" || len(b.Argv) != 2 {
		t.Fatalf("Build = %+v, %v", b, err)
	}
	b, _ = Build(`tool --file {prompt_file}`, Vars{Prompt: "hello", PromptFile: "/p"})
	if b.Stdin != "" || b.Argv[2] != "/p" {
		t.Fatalf("Build = %+v", b)
	}
}

func TestBuiltinsLoad(t *testing.T) {
	r, err := Load(t.TempDir(), map[string]string{"mine": "mytool {prompt}"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex", "agy", "mine"} {
		if !r.Has(name) {
			t.Errorf("agent %q is missing", name)
		}
	}
}
