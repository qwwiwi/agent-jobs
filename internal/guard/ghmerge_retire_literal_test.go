package guard

import "testing"

// A gate retire call is Literal only when it is the whole command: one standalone simple command of
// plain words. Regression cases of the review: subshell, chain, newline, tilde.
func TestGateRetireLiteralIsOneStandalonePlainCommand(t *testing.T) {
	const call = `agent-jobs gate retire --agent a --owner-word "5: retire it" /r`
	literal := func(cmd string) bool {
		calls, tooLong := GateRetires(cmd)
		return !tooLong && len(calls) == 1 && calls[0].Literal
	}
	for _, cmd := range []string{call, "  " + call + "\t", `/usr/local/bin/agent-jobs gate retire '/my repo' --owner-word='5: да!'`} {
		if !literal(cmd) {
			t.Errorf("%q is not literal", cmd)
		}
	}
	for _, cmd := range []string{
		"(" + call + ")", "{ " + call + "; }", call + " && true", "true; " + call, call + "\n", "true\n" + call, call + " | cat",
		call + " &", call + " >/dev/null", "env " + call, "X=1 " + call, "exec " + call, "sh -c '" + call + "'",
		`agent-jobs gate retire --owner-word "5: retire it" ~/r`, `agent-jobs gate retire --owner-word "5: retire it" ~`,
		`agent-jobs gate retire --owner-word "5: retire it" /r/{a,b}`, `agent-jobs gate retire --owner-word $'5: retire it' /r`,
		`agent-jobs gate retire --owner-word "5: retire $X" /r`, `agent-jobs gate retire --owner-word 5:\ retire /r`,
		`agent-jobs gate retire --owner-word "5: retire it" /r*`, `agent-jobs gate retire --owner-word "5: retire it /r`,
		`agent-jobs gate retire --owner-word "5: retire it" /r #x`, `agent-jobs gate retire --owner-word "5: retire it" /é`,
	} {
		if calls, _ := GateRetires(cmd); len(calls) > 0 && literal(cmd) {
			t.Errorf("%q is literal", cmd)
		}
	}
	for src, want := range map[string]int{`a 'b c' "d e"f ""`: 4, `a`: 1, ``: 0, `a "b`: 0, "a\nb": 0, `a ~`: 0, `a $'b'`: 0} {
		if w, ok := plainWords(src); len(w) != want || ok != (want > 0) {
			t.Errorf("plainWords(%q) = %q %v", src, w, ok)
		}
	}
}
