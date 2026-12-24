package tests

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pluginMCPScript = "scripts/plugin-mcp.sh"

// runPluginMCP runs the plugin's MCP launcher with a private HOME and returns stdout, stderr and the exit code.
func runPluginMCP(t *testing.T, home string, env ...string) (string, string, int) {
	t.Helper()
	return runPluginMCPInput(t, home, "", env...)
}

// runPluginMCPInput is runPluginMCP with the client's messages on stdin.
func runPluginMCPInput(t *testing.T, home, input string, env ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command("sh", pluginMCPScript)
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + home}, env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return stdout.String(), stderr.String(), code
}

// fakeLauncher puts a stand-in for the binary at the stable launcher path; it prints its agent and arguments.
func fakeLauncher(t *testing.T, home string) {
	t.Helper()
	writeFile(t, filepath.Join(home, ".agent-jobs/bin/agent-jobs"),
		"#!/bin/sh\necho \"agent=${AGENT_JOBS_AGENT:-} args=$*\"\n", 0o755)
}

func oneLine(s string) bool { return strings.Count(s, "\n") == 1 && strings.HasSuffix(s, "\n") }

// mcpSession is what a client sends in a first session: the handshake, the tool list, a ping, a tool
// call, an unknown method and notifications. The ids come first, last and as a string, and one request
// carries an "id" key inside its params.
const mcpSession = `{"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"claude-code","version":"2.1.0"}},"jsonrpc":"2.0","id":0}
{"method":"notifications/initialized","jsonrpc":"2.0"}
{"jsonrpc":"2.0","id":1,"method":"tools/list"}
{"jsonrpc": "2.0", "id": "p-1", "method": "ping"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"setup_needed","arguments":{"id":99},"_meta":{"claudecode/toolUseId":"toolu_1"}}}
{"method":"resources/list","params":{"id":"inner"},"id":4,"jsonrpc":"2.0"}
{"method":"notifications/cancelled","params":{"id":5,"requestId":7},"jsonrpc":"2.0"}
{"jsonrpc":"2.0","id":9,"result":{}}
`

// rpcReply is one line the stand-in server wrote.
type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  *struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    *struct {
			Tools *struct{} `json:"tools"`
		} `json:"capabilities"`
		ServerInfo *struct {
			Name string `json:"name"`
		} `json:"serverInfo"`
		Instructions string `json:"instructions"`
		Tools        []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
		} `json:"tools"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// checkSetupNeededServer checks the stand-in server's answers to mcpSession: valid JSON-RPC, one reply per
// request with that request's id, nothing for notifications and responses, and "run /agent-jobs:setup"
// wherever a model or a person reads.
func checkSetupNeededServer(t *testing.T, stdout, stderr string, code int, wantText ...string) {
	t.Helper()
	if code != 0 {
		t.Fatalf("exit %d: a failed start is remembered by Claude Code; stderr %q", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	wantIDs := []string{`0`, `1`, `"p-1"`, `3`, `4`}
	if len(lines) != len(wantIDs) {
		t.Fatalf("want %d replies, got %d:\n%s", len(wantIDs), len(lines), stdout)
	}
	replies := make([]rpcReply, len(lines))
	for i, l := range lines {
		if err := json.Unmarshal([]byte(l), &replies[i]); err != nil {
			t.Fatalf("reply %d is not JSON: %v\n%s", i, err, l)
		}
		if replies[i].JSONRPC != "2.0" || string(replies[i].ID) != wantIDs[i] {
			t.Errorf("reply %d: jsonrpc %q id %s, want id %s", i, replies[i].JSONRPC, replies[i].ID, wantIDs[i])
		}
	}
	wants := append([]string{"/agent-jobs:setup"}, wantText...)
	has := func(what, s string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(s, w) {
				t.Errorf("%s lacks %q: %s", what, w, s)
			}
		}
	}
	if r := replies[0].Result; r == nil || r.ProtocolVersion != "2025-03-26" || r.Capabilities == nil || r.Capabilities.Tools == nil ||
		r.ServerInfo == nil || r.ServerInfo.Name != "agent-jobs" {
		t.Errorf("initialize: %s", lines[0])
	} else {
		has("initialize instructions", r.Instructions)
	}
	if r := replies[1].Result; r == nil || len(r.Tools) != 1 || r.Tools[0].Name != "setup_needed" ||
		!strings.Contains(string(r.Tools[0].InputSchema), `"type":"object"`) {
		t.Errorf("tools/list: %s", lines[1])
	} else if !strings.Contains(r.Tools[0].Description, "/agent-jobs:setup") {
		t.Errorf("the tool's description does not name /agent-jobs:setup: %s", r.Tools[0].Description)
	}
	if r := replies[2]; r.Result == nil || r.Error != nil {
		t.Errorf("ping: %s", lines[2])
	}
	if r := replies[3].Result; r == nil || len(r.Content) != 1 || r.Content[0].Type != "text" {
		t.Errorf("tools/call: %s", lines[3])
	} else {
		has("tools/call text", r.Content[0].Text)
	}
	if r := replies[4]; r.Error == nil || r.Error.Code != -32601 || r.Result != nil {
		t.Errorf("unknown method: want error -32601, got %s", lines[4])
	}
	if !oneLine(stderr) {
		t.Errorf("want exactly one line on stderr, got %q", stderr)
	}
	has("stderr", stderr)
}

// [R01] Without the binary the plugin's MCP server still starts (Claude Code remembers a failed start
// for many minutes, also after the binary has arrived): it answers the protocol and offers one small
// tool that says to run /agent-jobs:setup.
func TestPluginMCPWithoutBinary(t *testing.T) {
	home := t.TempDir()
	stdout, stderr, code := runPluginMCPInput(t, home, mcpSession)
	checkSetupNeededServer(t, stdout, stderr, code, "not installed")

	// A client that closes at once, and a last line without a newline: still no failure.
	if stdout, _, code := runPluginMCPInput(t, home, ""); code != 0 || stdout != "" {
		t.Errorf("no input: code %d stdout %q", code, stdout)
	}
	stdout, _, code = runPluginMCPInput(t, home, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if code != 0 || stdout != `{"jsonrpc":"2.0","id":1,"result":{}}`+"\n" {
		t.Errorf("last line without a newline: code %d stdout %q", code, stdout)
	}
	// Lines that are not requests are passed over, not answered and not fatal.
	stdout, _, code = runPluginMCPInput(t, home, "not json\n\n[1,2]\n{\"id\":null,\"method\":\"ping\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n")
	if code != 0 || stdout != `{"jsonrpc":"2.0","id":2,"result":{}}`+"\n" {
		t.Errorf("odd lines: code %d stdout %q", code, stdout)
	}
}

// The launcher starts the orchestrator MCP server of the stable launcher path; the agent is
// AGENT_JOBS_AGENT when set, else the only agent that was set up.
func TestPluginMCPStartsBinary(t *testing.T) {
	t.Run("agent from the environment", func(t *testing.T) {
		home := t.TempDir()
		fakeLauncher(t, home)
		stdout, stderr, code := runPluginMCP(t, home, "AGENT_JOBS_AGENT=named")
		if code != 0 || stdout != "agent=named args=mcp --role orchestrator\n" {
			t.Fatalf("code %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("the only agent that was set up", func(t *testing.T) {
		home := t.TempDir()
		fakeLauncher(t, home)
		writeFile(t, filepath.Join(home, ".agent-jobs/solo/orchestrator.md"), "duties\n", 0o600)
		writeFile(t, filepath.Join(home, ".agent-jobs/checklist-locks/x.lock"), "", 0o600) // not an agent
		stdout, stderr, code := runPluginMCP(t, home)
		if code != 0 || stdout != "agent=solo args=mcp --role orchestrator\n" {
			t.Fatalf("code %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("state under AGENT_JOBS_HOME", func(t *testing.T) {
		home, state := t.TempDir(), t.TempDir()
		fakeLauncher(t, home)
		writeFile(t, filepath.Join(state, "elsewhere/orchestrator.md"), "duties\n", 0o600)
		stdout, stderr, code := runPluginMCP(t, home, "AGENT_JOBS_HOME="+state)
		if code != 0 || stdout != "agent=elsewhere args=mcp --role orchestrator\n" {
			t.Fatalf("code %d stdout %q stderr %q", code, stdout, stderr)
		}
	})
}

// No agent, or several and none named: the same stand-in server, and the binary is not started.
func TestPluginMCPNeedsOneAgent(t *testing.T) {
	for name, agents := range map[string][]string{"no agent": nil, "two agents": {"a", "b"}} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			fakeLauncher(t, home)
			for _, a := range agents {
				writeFile(t, filepath.Join(home, ".agent-jobs", a, "orchestrator.md"), "duties\n", 0o600)
			}
			stdout, stderr, code := runPluginMCPInput(t, home, mcpSession)
			if strings.Contains(stdout, "args=") {
				t.Fatalf("the binary was started: %s", stdout)
			}
			want := "no agent"
			if len(agents) > 1 {
				want = "AGENT_JOBS_AGENT"
			}
			checkSetupNeededServer(t, stdout, stderr, code, want)
		})
	}
}

// The plugin declares the MCP server through that launcher, not through a path that moves with every
// plugin update.
func TestPluginDeclaresMCPServer(t *testing.T) {
	b, err := os.ReadFile(".claude-plugin/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"mcpServers"`, `"${CLAUDE_PLUGIN_ROOT}/` + pluginMCPScript + `"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("plugin.json lacks %s", want)
		}
	}
	s, err := os.ReadFile(pluginMCPScript)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(s), `$HOME/.agent-jobs/bin/agent-jobs`) {
		t.Errorf("%s does not start the stable launcher ~/.agent-jobs/bin/agent-jobs", pluginMCPScript)
	}
}

// The setup and doctor commands are written against subcommands the binary has: they never tell the
// session to run one that does not exist.
func TestPluginCommandsUseExistingSubcommands(t *testing.T) {
	usage, err := os.ReadFile("cmd/agent-jobs/main.go")
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string][]string{
		"commands/setup.md":  {"~/.agent-jobs/bin/agent-jobs setup", "--agent NAME", "Next step:", "/agent-jobs:doctor"},
		"commands/doctor.md": {"~/.agent-jobs/bin/agent-jobs", " version", " doctor procs --agent ", "system_doctor"},
	}
	for name, want := range wants {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if !strings.HasPrefix(s, "---\ndescription: ") {
			t.Errorf("%s must start with front matter and a description", name)
		}
		for _, w := range want {
			if !strings.Contains(s, w) {
				t.Errorf("%s lacks %q", name, w)
			}
		}
		// Every `agent-jobs <word>` the command shows must be a subcommand of the binary.
		for _, line := range strings.Split(s, "\n") {
			_, rest, ok := strings.Cut(line, ".agent-jobs/bin/agent-jobs ")
			if !ok {
				continue
			}
			sub := strings.FieldsFunc(rest, func(r rune) bool { return r == ' ' || r == '`' })
			if len(sub) == 0 {
				continue
			}
			if !bytes.Contains(usage, []byte(`case "`+sub[0]+`"`)) {
				t.Errorf("%s runs `agent-jobs %s`, which the binary does not have", name, sub[0])
			}
		}
	}
}

// The stand-in server answers each request when it arrives, not when the client closes: a client waits
// for the reply to initialize before it sends anything else.
func TestPluginMCPAnswersWhileTheClientWaits(t *testing.T) {
	cmd := exec.Command("sh", pluginMCPScript)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for i, req := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`} {
		if _, err := io.WriteString(stdin, req+"\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case l := <-lines:
			if !strings.HasPrefix(l, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{`, i+1)) {
				t.Fatalf("reply %d: %s", i+1, l)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no reply to request %d while stdin stays open", i+1)
		}
	}
	_ = stdin.Close()
	if _, open := <-lines; open {
		t.Error("output after the client closed")
	}
}

// The stand-in server is plain sh plus awk and sed; it gives the same answers with every awk a Linux or
// macOS machine may have as `awk` (variants that are not installed here are skipped).
func TestPluginMCPWithOtherAwk(t *testing.T) {
	for _, variant := range []string{"mawk", "gawk", "busybox", "original-awk"} {
		t.Run(variant, func(t *testing.T) {
			real, err := exec.LookPath(variant)
			if err != nil {
				t.Skipf("%s is not installed", variant)
			}
			dir := t.TempDir()
			if err := os.Symlink(real, filepath.Join(dir, "awk")); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, code := runPluginMCPInput(t, t.TempDir(), mcpSession, "PATH="+dir+":"+os.Getenv("PATH"))
			checkSetupNeededServer(t, stdout, stderr, code, "not installed")
		})
	}
}

// fencedCommands returns the lines of the fenced code blocks of a markdown text.
func fencedCommands(md string) []string {
	var out []string
	in := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			in = !in
			continue
		}
		if in && strings.TrimSpace(line) != "" {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

// The setup command fetches the program itself when it is missing, so the person needs no extra
// session after installing the plugin: first the plugin's own fetch script (which runs the bootstrap
// with --strict: the pinned size and SHA-256), then `agent-jobs setup`. Those two are the only commands
// it shows, so it still allows no other download.
func TestSetupCommandFetchesTheProgramItself(t *testing.T) {
	b, err := os.ReadFile("commands/setup.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	fetch := `sh "${CLAUDE_PLUGIN_ROOT}/scripts/plugin-fetch.sh" "${CLAUDE_PLUGIN_DATA}"`
	want := []string{fetch, "~/.agent-jobs/bin/agent-jobs setup"}
	got := fencedCommands(s)
	if len(got) != len(want) {
		t.Fatalf("commands/setup.md shows %d commands, want exactly %d (%q): %q", len(got), len(want), want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("command %d of commands/setup.md is %q, want %q", i+1, got[i], want[i])
		}
	}
	for _, w := range []string{"no `curl`", "no `sudo`", "start a new Claude Code session"} {
		if !strings.Contains(s, w) {
			t.Errorf("commands/setup.md lacks %q", w)
		}
	}
	script, err := os.ReadFile("scripts/plugin-fetch.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(script), `sh "$bootstrap" --strict`) || strings.Contains(string(script), "curl") {
		t.Error("scripts/plugin-fetch.sh must download through plugin-bootstrap.sh --strict and by no way of its own")
	}
}

// The quick starts no longer ask for a session between installing the plugin and running setup.
func TestQuickStartNeedsNoSessionBeforeSetup(t *testing.T) {
	for _, name := range []string{"README.md", "README.ru.md"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		start := strings.Index(s, "/plugin install agent-jobs")
		end := strings.Index(s, "/agent-jobs:setup")
		if start < 0 || end < start {
			t.Fatalf("%s: the quick start does not go from /plugin install to /agent-jobs:setup", name)
		}
		for _, stale := range []string{"Start a new session and run setup", "the download has not finished", "Откройте новую сессию и один раз запустите настройку", "программа ещё не скачалась"} {
			if strings.Contains(s, stale) {
				t.Errorf("%s still says %q", name, stale)
			}
		}
	}
}
