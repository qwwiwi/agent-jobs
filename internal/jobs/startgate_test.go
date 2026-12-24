package jobs

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// Injected host values: no test loads the machine or depends on its load.
var (
	calmHost   = HostLoad{MemAvailableMB: 8000, MemOK: true, Load1: 0.5, LoadOK: true, Cores: 4}
	lowMemHost = HostLoad{MemAvailableMB: 300, MemOK: true, Load1: 0.5, LoadOK: true, Cores: 4}
	busyHost   = HostLoad{MemAvailableMB: 8000, MemOK: true, Load1: 9, LoadOK: true, Cores: 4}
)

// gateManager is a manager whose start gate is decided by config (the suite's default is off) and reads h.
func gateManager(t *testing.T, h *HostLoad) *Manager {
	t.Helper()
	m := newManager(t)
	t.Setenv(StartGateEnvVar, "")
	m.hostLoad = func() HostLoad { return *h }
	return m
}

func TestStartGateReason(t *testing.T) {
	var c Config
	if r := c.startGateReason(calmHost); r != "" {
		t.Fatalf("calm host: %q", r)
	}
	if r := c.startGateReason(lowMemHost); !strings.Contains(r, "available memory 300 MB") || !strings.Contains(r, "start_min_free_mb 1024") {
		t.Fatalf("low memory: %q", r)
	}
	if r := c.startGateReason(busyHost); !strings.Contains(r, "load 9.00") || !strings.Contains(r, "8.00") ||
		!strings.Contains(r, "start_max_load_per_core 2") || !strings.Contains(r, "4 cores") {
		t.Fatalf("busy host: %q", r)
	}
	// At the limit is not over it.
	if r := c.startGateReason(HostLoad{MemAvailableMB: 1024, MemOK: true, Load1: 8, LoadOK: true, Cores: 4}); r != "" {
		t.Fatalf("at the limits: %q", r)
	}
	// A value that could not be read never blocks, whatever it holds; nor does an unknown core count.
	for _, h := range []HostLoad{
		{},
		{MemAvailableMB: 1, Load1: 99, Cores: 4},
		{MemAvailableMB: 8000, MemOK: true, Load1: 99, LoadOK: true, Cores: 0},
	} {
		if r := c.startGateReason(h); r != "" {
			t.Fatalf("unreadable %+v: %q", h, r)
		}
	}
	c.StartMinFreeMB, c.StartMaxLoadPerCore = 200, 3
	if r := c.startGateReason(lowMemHost); r != "" {
		t.Fatalf("configured memory limit: %q", r)
	}
	if r := c.startGateReason(busyHost); r != "" {
		t.Fatalf("configured load limit: %q", r)
	}
}

func TestStartGateParseHostValues(t *testing.T) {
	mem := "MemTotal:       16000000 kB\nMemFree:          200000 kB\nMemAvailable:    2097152 kB\nBuffers: 1 kB\n"
	if v, ok := parseMeminfo(mem); !ok || v != 2048 {
		t.Fatalf("meminfo: %d %v", v, ok)
	}
	for _, bad := range []string{"", "MemTotal: 5 kB\n", "MemAvailable: many kB\n", "MemAvailable: -4 kB\n"} {
		if v, ok := parseMeminfo(bad); ok {
			t.Fatalf("meminfo %q read as %d", bad, v)
		}
	}
	if v, ok := parseLoadavg("2.15 3.36 5.60 2/1658 2470085\n"); !ok || v != 2.15 {
		t.Fatalf("loadavg: %v %v", v, ok)
	}
	for _, bad := range []string{"", "x 1 2", "-1 0 0", "NaN 0 0"} {
		if v, ok := parseLoadavg(bad); ok {
			t.Fatalf("loadavg %q read as %v", bad, v)
		}
	}
	// struct loadavg { fixpt_t ldavg[3]; long fscale; }: 3.5 at scale 2048.
	raw := make([]byte, 24)
	binary.LittleEndian.PutUint32(raw[0:], 7168)
	binary.LittleEndian.PutUint64(raw[16:], 2048)
	if v, ok := parseDarwinLoadavg(raw); !ok || v != 3.5 {
		t.Fatalf("darwin loadavg: %v %v", v, ok)
	}
	if _, ok := parseDarwinLoadavg(raw[:10]); ok {
		t.Fatal("a short sysctl value was read")
	}
	if _, ok := parseDarwinLoadavg(make([]byte, 24)); ok {
		t.Fatal("a zero scale was read")
	}
}

func TestStartGateConfig(t *testing.T) {
	dir := t.TempDir()
	load := func(s string) (Config, error) {
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(dir)
	}
	t.Setenv(StartGateEnvVar, "")
	c, err := load(`{}`)
	if err != nil || !c.StartGateOn() || c.StartMinFreeMBValue(0) != 1024 || c.StartMaxLoad() != 2 ||
		c.StartGateMaxWait() != 15*time.Minute || c.PrepareParallelSlots() != 1 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = load(`{"start_gate": false, "start_min_free_mb": 512, "start_max_load_per_core": 1.5, "start_gate_max_wait_minutes": 5, "prepare_parallel": 3}`)
	if err != nil || c.StartGateOn() || c.StartMinFreeMBValue(8000) != 512 || c.StartMaxLoad() != 1.5 ||
		c.StartGateMaxWait() != 5*time.Minute || c.PrepareParallelSlots() != 3 {
		t.Fatalf("set: %+v %v", c, err)
	}
	// The environment wins in both directions.
	t.Setenv(StartGateEnvVar, "on")
	if !c.StartGateOn() {
		t.Fatal("env on did not win")
	}
	t.Setenv(StartGateEnvVar, "off")
	if (Config{}).StartGateOn() {
		t.Fatal("env off did not win")
	}
	for body, want := range map[string]string{
		`{"start_gate": null}`:                  "start_gate must be true or false",
		`{"start_min_free_mb": -1}`:             "start_min_free_mb",
		`{"start_max_load_per_core": -1}`:       "start_max_load_per_core",
		`{"start_max_load_per_core": 65}`:       "start_max_load_per_core",
		`{"start_gate_max_wait_minutes": -1}`:   "start_gate_max_wait_minutes",
		`{"start_gate_max_wait_minutes": 1441}`: "start_gate_max_wait_minutes",
		`{"prepare_parallel": -1}`:              "prepare_parallel",
		`{"prepare_parallel": 9}`:               "prepare_parallel",
	} {
		if _, err := load(body); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v", body, err)
		}
	}
	for _, k := range []string{"start_gate", "start_min_free_mb", "start_max_load_per_core", "start_gate_max_wait_minutes", "prepare_parallel"} {
		if !hotConfigKeys[k] {
			t.Fatalf("%s is not reloaded without a restart", k)
		}
	}
}

// Below the memory limit the job stays queued and says why in job_status / job_list (JobWaiting); once
// the host recovers it starts and the wait is forgotten.
func TestStartGateHoldsQueuedJobAndShowsWhy(t *testing.T) {
	h := lowMemHost
	m := gateManager(t, &h)
	j := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	j = get(t, m, j.ID)
	if j.Status != store.StatusQueued || j.Attempt != 0 {
		t.Fatalf("started on a host without memory: %s attempt %d", j.Status, j.Attempt)
	}
	w := m.JobWaiting(t.Context(), j)
	if !strings.Contains(w, "start gate: available memory 300 MB") || !strings.Contains(w, "starts anyway after 15m") {
		t.Fatalf("waiting: %q", w)
	}
	if j.StartWaitSince == nil {
		t.Fatal("the wait has no start")
	}
	h = busyHost
	tick(t, m)
	if w := m.JobWaiting(t.Context(), get(t, m, j.ID)); !strings.Contains(w, "start gate: load 9.00") {
		t.Fatalf("waiting on a busy host: %q", w)
	}
	h = calmHost
	tick(t, m)
	j = get(t, m, j.ID)
	if j.Status != store.StatusRunning || j.StartWait != "" || j.StartWaitSince != nil {
		t.Fatalf("calm host: %s wait %q since %v", j.Status, j.StartWait, j.StartWaitSince)
	}
	if w := m.JobWaiting(t.Context(), j); w != "" {
		t.Fatalf("a running job waits: %q", w)
	}
}

// A load that never falls does not lock out an idle agent: with nothing of the agent running, a job that
// waited start_gate_max_wait_minutes starts; the next one waits, because a job of the agent runs now.
// The wait is kept in the row, so another daemon process (a restart) continues it.
func TestStartGateBoundedWaitOnIdleAgent(t *testing.T) {
	h := busyHost
	m := gateManager(t, &h)
	now := time.Now().Truncate(time.Second)
	m.Now = func() time.Time { return now }
	a := enqueue(t, m, "FAKE_SLEEP=20", nil)
	b := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	now = now.Add(14 * time.Minute)
	tick(t, m)
	if ja, jb := get(t, m, a.ID), get(t, m, b.ID); ja.Status != store.StatusQueued || jb.Status != store.StatusQueued {
		t.Fatalf("after 14 minutes: %s %s", ja.Status, jb.Status)
	}
	// The daemon restarts: a new manager reads the wait from the row.
	m2, err := Open("test")
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	m2.SelfBin, m2.KillGrace, m2.Log = m.SelfBin, m.KillGrace, m.Log
	m2.hostLoad = m.hostLoad
	m2.Now = func() time.Time { return now.Add(time.Minute) }
	tick(t, m2)
	ja, jb := get(t, m, a.ID), get(t, m, b.ID)
	if ja.Status != store.StatusRunning {
		t.Fatalf("the first job did not start after the bounded wait: %s (%s)", ja.Status, ja.StartWait)
	}
	if jb.Status != store.StatusQueued || !strings.Contains(m.JobWaiting(t.Context(), jb), "start gate: load") {
		t.Fatalf("the second job started beside the first on a busy host: %s", jb.Status)
	}
}

// While a job of the agent runs, the bound does not apply: the queued job waits for the host.
func TestStartGateWaitsWhileOwnJobRuns(t *testing.T) {
	h := calmHost
	m := gateManager(t, &h)
	now := time.Now().Truncate(time.Second)
	m.Now = func() time.Time { return now }
	enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	h = busyHost
	b := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	now = now.Add(40 * time.Minute)
	tick(t, m)
	if jb := get(t, m, b.ID); jb.Status != store.StatusQueued {
		t.Fatalf("started beside a running job on a busy host: %s", jb.Status)
	}
}

// Unreadable host values never block a start; nor does the gate when it is off.
func TestStartGateUnreadableOrOffNeverBlocks(t *testing.T) {
	h := HostLoad{Cores: 4}
	m := gateManager(t, &h)
	a := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	if j := get(t, m, a.ID); j.Status != store.StatusRunning {
		t.Fatalf("unreadable values blocked the start: %s", j.Status)
	}
	h = lowMemHost
	off := false
	m.Cfg.StartGate = &off
	b := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	if j := get(t, m, b.ID); j.Status != store.StatusRunning {
		t.Fatalf("the gate held a job while off: %s", j.Status)
	}
}

// A clock set back does not make the wait longer than the bound from the new time on, and a waiting job
// can be cancelled or stopped like any queued job.
func TestStartGateClockSetBackAndCancel(t *testing.T) {
	h := lowMemHost
	m := gateManager(t, &h)
	now := time.Now().Truncate(time.Second)
	m.Now = func() time.Time { return now }
	a := enqueue(t, m, "FAKE_SLEEP=20", nil)
	b := enqueue(t, m, "FAKE_SLEEP=20", nil)
	tick(t, m)
	now = now.Add(-3 * time.Hour) // the clock is set back
	tick(t, m)
	if j := get(t, m, a.ID); j.Status != store.StatusQueued || j.StartWaitSince == nil || !j.StartWaitSince.Equal(now) {
		t.Fatalf("after the clock went back: %s since %v, want %v", j.Status, j.StartWaitSince, now)
	}
	if err := m.Cancel(b.ID); err != nil {
		t.Fatal(err)
	}
	if j := get(t, m, b.ID); j.Status != store.StatusCancelled {
		t.Fatalf("cancel of a waiting job: %s", j.Status)
	}
	if _, err := m.Stop(a.ID, "test"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(16 * time.Minute)
	tick(t, m)
	if j := get(t, m, a.ID); j.Status != store.StatusStopped {
		t.Fatalf("stop of a waiting job: %s", j.Status)
	}
}
