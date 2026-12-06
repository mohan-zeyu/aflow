package runner

import "testing"

func TestParseVerdict(t *testing.T) {
	cases := map[string]string{
		"All good.\nVERDICT: PASS":             "PASS",
		"Needs work.\n\n**VERDICT: FAIL**\n\n": "FAIL",
		"**VERDICT:** PASS":                    "PASS",
		"`verdict: pass`":                      "PASS",
		"VERDICT: FAIL.":                       "FAIL",
		"VERDICT: PASS\nbut one more thought":  "",
		"I would say VERDICT: PASS":            "",
		"The reply must end with `VERDICT: PASS` or `VERDICT: FAIL`.": "",
		"": "",
	}
	for text, want := range cases {
		if got := parseVerdict(text); got != want {
			t.Errorf("parseVerdict(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestClipKeepsTheEnd(t *testing.T) {
	long := make([]byte, feedbackBytes+500)
	for i := range long {
		long[i] = 'a'
	}
	got := clip(string(long) + "THE END")
	if len(got) > feedbackBytes+10 || got[len(got)-7:] != "THE END" {
		t.Fatalf("clip kept %d bytes ending %q", len(got), got[len(got)-7:])
	}
}
