package mcp

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/store"
	"github.com/qwwiwi/agent-jobs/internal/trash"
)

// Reference, «MCP-тулы»: system and file tools are orchestrator tools; a job gets none of them.
func TestSystemAndFileToolsAreOrchestratorOnly(t *testing.T) {
	for _, name := range []string{"system_doctor", "system_logs", "activity_report", "trash_move", "trash_restore"} {
		if !slices.Contains(OrchestratorOnly, name) || slices.Contains(JobAllowed, name) {
			t.Fatalf("%s must be orchestrator-only", name)
		}
		if Allowed(RoleJob, name) || !Allowed(RoleOrchestrator, name) {
			t.Fatalf("%s: wrong audience", name)
		}
	}
}

func TestSystemDoctorProcessLimitProblem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroup scopes are Linux")
	}
	m := newManager(t)
	m.SelfBin = selfBin
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$TEST_SCOPE_AVAILABLE" = yes ] || exit 1
case " $* " in *TasksMax*) echo 'task limit unavailable' >&2; exit 1 ;; esac
`
	if err := os.WriteFile(filepath.Join(dir, "systemd-run"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cs := connect(t, mustServer(t, m))
	for _, tc := range []struct {
		name, mode, scopes string
		wantProblem        bool
	}{
		{"scope without cap", jobs.ScopeAuto, "yes", true},
		{"scope unavailable", jobs.ScopeAuto, "no", false},
		{"scope disabled", jobs.ScopeOff, "yes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_JOBS_CGROUP_SCOPE", tc.mode)
			t.Setenv("TEST_SCOPE_AVAILABLE", tc.scopes)
			var out SystemDoctorOutput
			call(t, cs, "system_doctor", map[string]any{}, &out)
			i := slices.IndexFunc(out.Problems, func(p string) bool { return strings.HasPrefix(p, "process_limit:") })
			if out.ProcessLimit.OK || (i >= 0) != tc.wantProblem {
				t.Fatalf("cap check %+v, problems %q", out.ProcessLimit, out.Problems)
			}
			if i >= 0 && !strings.Contains(out.Problems[i], "job_tasks_max=2000") {
				t.Fatalf("problem omits the setting: %q", out.Problems[i])
			}
		})
	}
}

// insertRow adds a job row directly.
func insertRow(t *testing.T, m *jobs.Manager, id, status string, finished *time.Time, cost float64) {
	t.Helper()
	created := m.Now().Add(-time.Hour)
	if err := m.Store.Insert(&store.Job{ID: id, Agent: m.Agent, Title: "t " + id, Kind: "general", Brief: "b",
		Status: status, Model: "sonnet", MaxTurns: 80, MaxBudgetUSD: 10, TimeoutMinutes: 45, CreatedAt: created,
		StartedAt: &created, FinishedAt: finished, CostUSD: cost, Turns: 3, DurationSec: 60}); err != nil {
		t.Fatal(err)
	}
}

func TestSystemDoctor(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin // the guard hook probe runs the real binary, as a job's settings.json does
	cs := connect(t, mustServer(t, m))
	var out SystemDoctorOutput
	call(t, cs, "system_doctor", map[string]any{}, &out)
	hooks := map[string]jobs.Check{}
	for _, c := range out.Hooks {
		hooks[c.Name] = c
	}
	if !hooks["guard hook"].OK {
		t.Fatalf("guard hook check failed: %+v", hooks["guard hook"])
	}
	if hooks["owner rules"].OK || !slices.ContainsFunc(out.Problems, func(p string) bool { return strings.HasPrefix(p, "owner rules") }) {
		t.Fatalf("missing owner rules must be a problem: %+v", out)
	}
	if out.OK || out.Disk.TotalBytes == 0 || out.Disk.Path != m.StateDir {
		t.Fatalf("doctor: %+v", out)
	}
	if out.Queue.ConfiguredMaxRunning != jobs.DefaultMaxRunningPerAgent {
		t.Fatalf("doctor queue: %+v", out.Queue)
	}
	// No stored approval: merge_gate is an empty list, not null.
	if out.MergeGate == nil || len(out.MergeGate) != 0 {
		t.Fatalf("doctor merge_gate: %+v", out.MergeGate)
	}
	if err := os.WriteFile(m.Cfg.OwnerRulesPath, []byte("- rule\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A broken guard binary is a problem too; the queue shows the configured max_running.
	m.SelfBin = filepath.Join(t.TempDir(), "missing-agent-jobs")
	six := 6
	m.Cfg.MaxRunning = &six
	out = SystemDoctorOutput{}
	call(t, cs, "system_doctor", map[string]any{}, &out)
	if out.Queue.ConfiguredMaxRunning != 6 {
		t.Fatalf("doctor queue: %+v", out.Queue)
	}
	for _, c := range out.Hooks {
		if c.Name == "guard hook" && c.OK {
			t.Fatal("a missing guard binary passed the hook check")
		}
		if c.Name == "owner rules" && !c.OK {
			t.Fatalf("owner rules now readable: %+v", c)
		}
	}
}

// system_doctor shows the last daily run (time and counts); a failed step is a problem.
func TestSystemDoctorDaily(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin // the guard hook probe runs the real binary
	cs := connect(t, mustServer(t, m))
	var out SystemDoctorOutput
	call(t, cs, "system_doctor", map[string]any{}, &out)
	if !out.Daily.Enabled || out.Daily.Hour != jobs.DefaultDailyHour || out.Daily.LastDay != "" || out.Daily.Result != nil {
		t.Fatalf("never ran: %+v", out.Daily)
	}
	now := time.Now()
	if ok, err := m.Store.ClaimDaily("2026-10-18", now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	res := `{"jobs_pruned":3,"bytes_freed":4096,"jobs_archived":2,"ghosts":1,"job_ghosts":1,"prune_error":"job x: boom"}`
	if err := m.Store.FinishDaily("2026-10-18", now, res); err != nil {
		t.Fatal(err)
	}
	out = SystemDoctorOutput{}
	call(t, cs, "system_doctor", map[string]any{}, &out)
	d := out.Daily
	if d.LastDay != "2026-10-18" || d.FinishedAt == nil || d.Running || d.Result == nil || d.Result.JobsPruned != 3 ||
		d.Result.BytesFreed != 4096 || d.Result.JobsArchived != 2 || d.Result.Ghosts != 1 {
		t.Fatalf("daily: %+v %+v", d, d.Result)
	}
	if !slices.ContainsFunc(out.Problems, func(p string) bool { return strings.Contains(p, "daily 2026-10-18 prune: job x: boom") }) {
		t.Fatalf("a failed daily prune must be a problem: %v", out.Problems)
	}
}

func TestSystemLogs(t *testing.T) {
	m := newManager(t)
	cs := connect(t, mustServer(t, m))
	t.Setenv("AGENT_JOBS_JOURNALCTL_BIN", filepath.Join(t.TempDir(), "no-journalctl"))
	if msg := callErr(t, cs, "system_logs", nil); !strings.Contains(msg, "journalctl failed") {
		t.Fatalf("no log anywhere: %q", msg)
	}
	if err := os.WriteFile(filepath.Join(m.StateDir, "daemon.log"), []byte("l1\nl2\nl3\nl4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out SystemLogsOutput
	call(t, cs, "system_logs", map[string]any{"lines": 2}, &out)
	if out.Text != "l3\nl4" || !strings.HasSuffix(out.Source, "daemon.log") {
		t.Fatalf("daemon log: %+v", out)
	}
	if msg := callErr(t, cs, "system_logs", map[string]any{"lines": 5000}); !strings.Contains(msg, "outside") {
		t.Fatalf("lines cap: %q", msg)
	}
	insertRow(t, m, "j1", store.StatusFailed, nil, 0)
	dir := m.JobDir("j1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stderr.log"), []byte("boom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	call(t, cs, "system_logs", map[string]any{"job_id": "j1"}, &out)
	if out.Text != "boom" {
		t.Fatalf("job stderr: %+v", out)
	}
	// The job dir is the job's: a stderr.log symlink is not followed.
	_ = os.Remove(filepath.Join(dir, "stderr.log"))
	if err := os.Symlink(filepath.Join(m.StateDir, "daemon.log"), filepath.Join(dir, "stderr.log")); err != nil {
		t.Fatal(err)
	}
	if msg := callErr(t, cs, "system_logs", map[string]any{"job_id": "j1"}); !strings.Contains(msg, "stderr.log") {
		t.Fatalf("symlinked stderr.log: %q", msg)
	}
	if msg := callErr(t, cs, "system_logs", map[string]any{"job_id": "nope"}); !strings.Contains(msg, "not found") {
		t.Fatalf("unknown job: %q", msg)
	}
}

func TestActivityReport(t *testing.T) {
	m := newManager(t)
	now := time.Now()
	m.Now = func() time.Time { return now }
	recent, old := now.Add(-time.Hour), now.Add(-30*time.Hour)
	insertRow(t, m, "ok1", store.StatusSucceeded, &recent, 1.5)
	insertRow(t, m, "bad1", store.StatusFailed, &recent, 0.5)
	insertRow(t, m, "q1", store.StatusQueued, nil, 0)
	// Created and finished before the window: not in a 24 h report.
	if err := m.Store.Insert(&store.Job{ID: "old1", Agent: m.Agent, Title: "old", Kind: "general", Brief: "b",
		Status: store.StatusSucceeded, Model: "sonnet", MaxTurns: 80, MaxBudgetUSD: 10, TimeoutMinutes: 45,
		CreatedAt: old, FinishedAt: &old, CostUSD: 9}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, mustServer(t, m))
	var out ActivityReportOutput
	call(t, cs, "activity_report", map[string]any{}, &out)
	if out.Finished != 2 || out.CostUSD != 2.0 || out.ByStatus["queued"] != 1 || out.ByStatus["succeeded"] != 1 || len(out.Jobs) != 3 {
		t.Fatalf("24 h report: %+v", out)
	}
	call(t, cs, "activity_report", map[string]any{"hours": 48}, &out)
	if out.Finished != 3 || len(out.Jobs) != 4 {
		t.Fatalf("48 h report: %+v", out)
	}
	if msg := callErr(t, cs, "activity_report", map[string]any{"hours": 721}); !strings.Contains(msg, "outside") {
		t.Fatalf("hours cap: %q", msg)
	}
}

// trash_move / trash_restore through the tools: a round trip inside the configured root, a path
// outside it refused, an unknown id answered with the recent entries.
func TestTrashTools(t *testing.T) {
	m := newManager(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m.Cfg.TrashRoots = []string{root}
	cs := connect(t, mustServer(t, m))
	p := filepath.Join(root, "notes.txt")
	if err := os.WriteFile(p, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	var e trash.Entry
	call(t, cs, "trash_move", map[string]any{"path": p}, &e)
	if _, err := os.Lstat(p); !os.IsNotExist(err) || e.ID == "" || !strings.HasPrefix(e.TrashPath, filepath.Join(m.StateDir, "trash")) {
		t.Fatalf("move: %+v %v", e, err)
	}
	if msg := callErr(t, cs, "trash_restore", map[string]any{"id": "261017-000000-00000000"}); !strings.Contains(msg, e.ID) {
		t.Fatalf("unknown id must list recent entries: %q", msg)
	}
	var r trash.Entry
	call(t, cs, "trash_restore", map[string]any{"id": e.ID}, &r)
	if b, err := os.ReadFile(p); err != nil || string(b) != "keep" {
		t.Fatalf("restore: %q %v", b, err)
	}
	if msg := callErr(t, cs, "trash_move", map[string]any{"path": filepath.Join(m.StateDir, "jobs.db")}); !strings.Contains(msg, "refused") {
		t.Fatalf("state dir outside the root: %q", msg)
	}
	if _, err := os.Stat(filepath.Join(m.StateDir, "jobs.db")); err != nil {
		t.Fatal("jobs.db moved")
	}
}

// The trash is closed without configured roots, and inside a root it never moves the agent-jobs
// home (another agent's state too), the owner rules, the agent-jobs binary, ~/.claude or a .git.
func TestTrashToolsFailClosedAndProtected(t *testing.T) {
	m := newManager(t)
	base, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(m.StateDir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	mk := func(p string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	free := mk(filepath.Join(base, "free.txt"))
	cs := connect(t, mustServer(t, m))
	if msg := callErr(t, cs, "trash_move", map[string]any{"path": free}); !strings.Contains(msg, "trash_roots") {
		t.Fatalf("no roots must refuse and explain: %q", msg)
	}
	if msg := callErr(t, cs, "trash_restore", map[string]any{"id": "261017-000000-00000000"}); !strings.Contains(msg, "trash_roots") {
		t.Fatalf("no roots must refuse restore and explain: %q", msg)
	}
	if _, err := os.Stat(free); err != nil {
		t.Fatal("moved without roots")
	}

	m.Cfg.TrashRoots = []string{base}
	m.Cfg.OwnerRulesPath = mk(filepath.Join(base, "elsewhere", "owner-rules.md"))
	m.SelfBin = mk(filepath.Join(base, ".local", "bin", "agent-jobs"))
	sibling := mk(filepath.Join(filepath.Dir(m.StateDir), "silvana", "jobs.db"))
	settings := mk(filepath.Join(base, ".claude", "settings.json"))
	gitCfg := mk(filepath.Join(base, "repo", ".git", "config"))
	claudeJSON := mk(filepath.Join(base, ".claude.json"))
	configDir := filepath.Join(base, ".claude-lab", "thrall", ".claude")
	configSettings := mk(filepath.Join(configDir, "settings.json"))
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	cs = connect(t, mustServer(t, m))
	for _, p := range []string{filepath.Dir(m.StateDir), filepath.Dir(sibling), sibling, m.StateDir,
		m.Cfg.OwnerRulesPath, m.SelfBin, filepath.Dir(settings), settings, filepath.Dir(gitCfg), gitCfg,
		claudeJSON, configDir, configSettings} {
		if msg := callErr(t, cs, "trash_move", map[string]any{"path": p}); !strings.Contains(msg, "refused") {
			t.Fatalf("move %s: %q", p, msg)
		}
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("%s moved", p)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(trashProtected(m), exe) {
		t.Fatalf("the running binary is not protected: %v", trashProtected(m))
	}
	// A relative CLAUDE_CONFIG_DIR is ignored (it would resolve against whatever the cwd is).
	t.Setenv("CLAUDE_CONFIG_DIR", "rel/.claude")
	if slices.Contains(trashProtected(m), "rel/.claude") {
		t.Fatalf("relative CLAUDE_CONFIG_DIR protected: %v", trashProtected(m))
	}
	var e trash.Entry
	call(t, cs, "trash_move", map[string]any{"path": free}, &e)
}

// With http_api enabled, an API that does not serve (here: the recorded bind failure) is a problem.
func TestSystemDoctorHTTPAPINotServing(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin
	m.Cfg.HTTPAPI = jobs.HTTPAPIConfig{Enabled: true, Listen: "127.0.0.1:7781"}
	m.RecordHTTPAPI(jobs.HTTPAPIStatus{Reason: "http api: listen tcp 127.0.0.1:7781: bind: address already in use"})
	cs := connect(t, mustServer(t, m))
	var out SystemDoctorOutput
	call(t, cs, "system_doctor", map[string]any{}, &out)
	if !slices.ContainsFunc(out.Problems, func(p string) bool {
		return strings.Contains(p, "http api not serving: http api: listen tcp 127.0.0.1:7781: bind: address already in use")
	}) {
		t.Fatalf("problems %q", out.Problems)
	}
}

// #240: system_doctor warns (ok unaffected) once all job folders together reach job_dirs_warn_gb.
func TestSystemDoctorJobDirsWarning(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin
	now := time.Now()
	j := &store.Job{ID: "big", Agent: m.Agent, Title: "t", Kind: "general", Brief: "b", Status: store.StatusSucceeded,
		Model: "sonnet", MaxTurns: 80, MaxBudgetUSD: 10, TimeoutMinutes: 45, CreatedAt: now, StartedAt: &now, FinishedAt: &now}
	if err := m.Store.Insert(j); err != nil {
		t.Fatal(err)
	}
	if err := m.Store.SetDirBytes("big", 3<<30, 2<<30, false); err != nil {
		t.Fatal(err)
	}
	warned := func() bool {
		cs := connect(t, mustServer(t, m))
		var out SystemDoctorOutput
		call(t, cs, "system_doctor", map[string]any{}, &out)
		if out.Disk.JobDirsBytes != 3<<30 {
			t.Fatalf("disk.job_dirs_bytes %d", out.Disk.JobDirsBytes)
		}
		return slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "job folders: 3.0 GB") })
	}
	if warned() {
		t.Fatal("3 GB warned below the default threshold")
	}
	gb := 3
	m.Cfg.JobDirsWarnGB = &gb
	if !warned() {
		t.Fatal("no warning at job_dirs_warn_gb")
	}
	gb = 0
	if warned() {
		t.Fatal("warning with job_dirs_warn_gb 0")
	}
}

// #240: a finished job that still records a temp dir well past the retention is a problem in
// system_doctor, naming the job; the doctor reads rows for it (no prune dry run).
func TestSystemDoctorPruneOverdue(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin
	fin := time.Now().Add(-5 * time.Hour)
	j := &store.Job{ID: "stuck", Agent: m.Agent, Title: "t", Kind: "general", Brief: "b", Status: store.StatusFailed,
		Model: "sonnet", MaxTurns: 80, MaxBudgetUSD: 10, TimeoutMinutes: 45, CreatedAt: fin, StartedAt: &fin, FinishedAt: &fin}
	if err := m.Store.Insert(j); err != nil {
		t.Fatal(err)
	}
	doctor := func() SystemDoctorOutput {
		cs := connect(t, mustServer(t, m))
		var out SystemDoctorOutput
		call(t, cs, "system_doctor", map[string]any{}, &out)
		return out
	}
	behind := func(out SystemDoctorOutput) bool {
		return slices.ContainsFunc(out.Problems, func(p string) bool {
			return strings.HasPrefix(p, "prune is behind: ") && strings.Contains(p, "stuck")
		})
	}
	if out := doctor(); out.Disk.PruneOverdue != 0 || behind(out) {
		t.Fatalf("a job without a recorded temp dir is overdue: %+v", out.Problems)
	}
	if err := m.Store.SetDirBytes("stuck", 3<<20, 2<<20, false); err != nil {
		t.Fatal(err)
	}
	if out := doctor(); out.Disk.PruneOverdue != 1 || out.Disk.PrunableBytes != 2<<20 || !behind(out) {
		t.Fatalf("overdue %d prunable %d problems %v", out.Disk.PruneOverdue, out.Disk.PrunableBytes, out.Problems)
	}
}
