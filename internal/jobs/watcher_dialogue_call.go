package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type dialogueCall func(context.Context, int64, string) (string, float64, error)

var (
	errDialogueTimeout = errors.New("timeout")
	errDialogueExit    = errors.New("exit")
	errDialogueNotJSON = errors.New("not-json")
)

func watcherCallArgs(cfg WatcherConfig, dir string) []string {
	return HeartbeatArgs(HeartbeatConfig{Model: cfg.Model, MaxBudgetUSD: cfg.MaxBudgetUSD}, dir)
}

func (m *Manager) watcherCall(ctx context.Context, id int64, prompt string) (string, float64, error) {
	cfg := m.Config()
	dir := filepath.Join(m.StateDir, "watcher")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, errDialogueExit
	}
	for name, body := range map[string]string{
		"settings.json": heartbeatSettings,
		"mcp.json":      `{"mcpServers":{}}` + "\n",
	} {
		if err := writeAtomic(filepath.Join(dir, name), []byte(body)); err != nil {
			return "", 0, errDialogueExit
		}
	}
	scopeID := fmt.Sprintf("watcher-dialogue-%d", id)
	unit, err := m.scopeFor(scopeID)
	if err != nil {
		return "", 0, errDialogueExit
	}
	argv := append([]string{cfg.claudeBin()}, watcherCallArgs(cfg.Watcher, dir)...)
	if unit != "" {
		argv = append(scopeArgv(unit, fmt.Sprintf("agent-jobs watcher %d", id), m.KillGrace), argv...)
	}
	cctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.Watcher.TimeoutSeconds)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = m.spawnEnv(unit)
	cmd.Stdin = strings.NewReader(prompt)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdout := limitedBuffer{max: dialogueMaxOutput + 1}
	cmd.Stdout = &stdout
	runErr := cmd.Run()
	if unit != "" && cctx.Err() != nil {
		_ = m.stopScope(scopeID)
	}
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return "", 0, errDialogueTimeout
	}
	var result heartbeatResult
	output := stdout.Bytes()
	tooLong := len(output) > dialogueMaxOutput
	var decodeErr error
	if !tooLong {
		decodeErr = json.Unmarshal(output, &result)
	}
	if cctx.Err() != nil || runErr != nil {
		return "", result.TotalCostUSD, errDialogueExit
	}
	if tooLong || decodeErr != nil || result.Type != "result" {
		return "", 0, errDialogueNotJSON
	}
	if result.IsError || result.Subtype != "success" {
		return "", result.TotalCostUSD, errDialogueExit
	}
	return result.Result, result.TotalCostUSD, nil
}
