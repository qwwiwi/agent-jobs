package jobs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

// The start gate (issue #256) protects the host the daemon runs on: before a queued job is claimed the
// daemon looks at the host's available memory and its run queue (the 1-minute load average). Below
// start_min_free_mb, or above start_max_load_per_core times the cores, the job stays queued; why and
// since when is kept in its row (start_wait, start_wait_since), so job_status and job_list show it and a
// daemon restart does not restart the wait.
//
// A job never waits for ever: when no job of this agent runs and the job has waited
// start_gate_max_wait_minutes, it starts whatever the host says (a load that never falls, or one caused
// by something else, must not lock out an otherwise idle agent). That start makes one job of the agent
// run, so the next queued job waits again until the host recovers or that job ends: under a load that
// never falls each agent of the host runs one job at a time.
//
// The default of start_min_free_mb is the smaller of 1024 MB and a quarter of the total memory. In a
// container the cgroup v2 memory limit counts as well (withCgroupMemory); the load average there is the
// whole host's while the cores are the container's, so a container on a busy host may need start_gate
// false or a higher start_max_load_per_core.
//
// A value that cannot be read never blocks a start: Linux reads /proc/meminfo and /proc/loadavg; macOS
// reads the load average through sysctl and has no memory check (its available memory is not readable
// without cgo); any other system has no gate. Two daemons of different agents on one host each apply
// their own gate to the same host values. A clock set back restarts a job's wait at the new time; a
// clock set forward can only end a wait early.
//
// The gate is on by default; config start_gate false or AGENT_JOBS_START_GATE=off (the environment
// wins) turns it off.

// Start gate defaults and limits.
const (
	DefaultStartMinFreeMB          = 1024
	DefaultStartMaxLoadPerCore     = 2.0
	CeilingStartMaxLoadPerCore     = 64.0
	DefaultStartGateMaxWaitMinutes = 15
	CeilingStartGateMaxWaitMinutes = 24 * 60
	// StartGateEnvVar turns the start gate off ("off") or on ("on") whatever config.json says.
	StartGateEnvVar     = "AGENT_JOBS_START_GATE"
	startGateWaitPrefix = "start gate: "
)

// HostLoad is what the start gate reads of the host. A value that could not be read has its OK false
// and never blocks a start.
type HostLoad struct {
	MemAvailableMB int64
	MemOK          bool
	// MemTotalMB is the machine's total memory (0 = unknown): the default of start_min_free_mb scales
	// with it.
	MemTotalMB int64
	// Load1 is the 1-minute load average: the run queue (on Linux with the tasks in uninterruptible I/O).
	Load1  float64
	LoadOK bool
	Cores  int
}

// StartGateOn reports whether the start gate applies (start_gate, default on; the environment wins).
func (c Config) StartGateOn() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(StartGateEnvVar))) {
	case "off", "0", "false":
		return false
	case "on", "1", "true":
		return true
	}
	return c.StartGate == nil || *c.StartGate
}

// StartMinFreeMBValue is start_min_free_mb on a machine with totalMB of memory (0 = unknown): the
// configured value, else the default, the smaller of DefaultStartMinFreeMB and a quarter of the total
// (an idle server of 1 or 2 GB never has 1024 MB available, and would hold every job for the whole
// bounded wait).
func (c Config) StartMinFreeMBValue(totalMB int64) int64 {
	if c.StartMinFreeMB > 0 {
		return int64(c.StartMinFreeMB)
	}
	if totalMB > 0 {
		return min(DefaultStartMinFreeMB, totalMB/4)
	}
	return DefaultStartMinFreeMB
}

// StartMaxLoad is start_max_load_per_core (default 2).
func (c Config) StartMaxLoad() float64 {
	if c.StartMaxLoadPerCore > 0 {
		return c.StartMaxLoadPerCore
	}
	return DefaultStartMaxLoadPerCore
}

// StartGateMaxWait is start_gate_max_wait_minutes (default 15).
func (c Config) StartGateMaxWait() time.Duration {
	if c.StartGateMaxWaitMinutes > 0 {
		return time.Duration(c.StartGateMaxWaitMinutes) * time.Minute
	}
	return DefaultStartGateMaxWaitMinutes * time.Minute
}

// PrepareParallelSlots is prepare_parallel (default 1): the box slots of the prepare steps.
func (c Config) PrepareParallelSlots() int {
	if c.PrepareParallel <= 0 {
		return DefaultPrepareParallel
	}
	return min(c.PrepareParallel, CeilingPrepareParallel)
}

func (c Config) validateStartGate() error {
	if c.StartMinFreeMB < 0 {
		return fmt.Errorf("config.json: start_min_free_mb %d must be 0 (default %d) or positive", c.StartMinFreeMB, DefaultStartMinFreeMB)
	}
	if c.StartMaxLoadPerCore < 0 || c.StartMaxLoadPerCore > CeilingStartMaxLoadPerCore {
		return fmt.Errorf("config.json: start_max_load_per_core %g must be 0 (default %g) .. %g", c.StartMaxLoadPerCore,
			DefaultStartMaxLoadPerCore, CeilingStartMaxLoadPerCore)
	}
	if c.StartGateMaxWaitMinutes < 0 || c.StartGateMaxWaitMinutes > CeilingStartGateMaxWaitMinutes {
		return fmt.Errorf("config.json: start_gate_max_wait_minutes %d must be 0 (default %d) or 1..%d", c.StartGateMaxWaitMinutes,
			DefaultStartGateMaxWaitMinutes, CeilingStartGateMaxWaitMinutes)
	}
	if c.PrepareParallel < 0 || c.PrepareParallel > CeilingPrepareParallel {
		return fmt.Errorf("config.json: prepare_parallel %d must be 0 (default %d) or 1..%d", c.PrepareParallel,
			DefaultPrepareParallel, CeilingPrepareParallel)
	}
	return nil
}

// startGateReason is why the host values h keep a job from starting ("" = they do not).
func (c Config) startGateReason(h HostLoad) string {
	if limit := c.StartMinFreeMBValue(h.MemTotalMB); h.MemOK && h.MemAvailableMB < limit {
		note := ""
		if c.StartMinFreeMB <= 0 && limit < DefaultStartMinFreeMB {
			note = fmt.Sprintf(" (the default: a quarter of the %d MB total)", h.MemTotalMB)
		}
		return fmt.Sprintf("available memory %d MB is below start_min_free_mb %d%s", h.MemAvailableMB, limit, note)
	}
	if per := c.StartMaxLoad(); h.LoadOK && h.Cores > 0 && h.Load1 > per*float64(h.Cores) {
		return fmt.Sprintf("load %.2f is above %.2f (start_max_load_per_core %g x %d cores)", h.Load1, per*float64(h.Cores), per, h.Cores)
	}
	return ""
}

// parseMeminfo is MemAvailable of a /proc/meminfo content, in MB.
func parseMeminfo(b string) (int64, bool) { return meminfoMB(b, "MemAvailable:") }

// parseMeminfoTotal is MemTotal of a /proc/meminfo content, in MB.
func parseMeminfoTotal(b string) (int64, bool) { return meminfoMB(b, "MemTotal:") }

// meminfoMB is the value of the line that starts with key in a /proc/meminfo content, in MB.
func meminfoMB(b, key string) (int64, bool) {
	for _, line := range strings.Split(b, "\n") {
		rest, ok := strings.CutPrefix(line, key)
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return 0, false
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil || kb < 0 {
			return 0, false
		}
		return kb / 1024, true
	}
	return 0, false
}

// cgroupBytes is the byte count in a cgroup file such as memory.max ("max" = no limit: not ok).
func cgroupBytes(path string) (int64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return v, err == nil && v >= 0
}

// withCgroupMemory is h as a process in the cgroup at root sees its memory: when that cgroup has a
// memory limit (cgroup v2 memory.max), what the limit leaves counts as the available memory if it is
// less than the host's, and the limit as the total if it is lower. What is left is the limit less the
// usage (memory.current) without the file cache the kernel drops first (inactive_file of memory.stat).
// No limit or no cgroup v2 files (a host, cgroup v1): h unchanged. The start gate passes cgroupRoot:
// inside a container with its own cgroup namespace the top directory of the mount is the container's
// cgroup and carries its limit; on a host it is the root cgroup, which has no memory.max.
func (h HostLoad) withCgroupMemory(root string) HostLoad {
	limit, ok := cgroupBytes(filepath.Join(root, "memory.max"))
	used, okUsed := cgroupBytes(filepath.Join(root, "memory.current"))
	if !ok || !okUsed {
		return h
	}
	if b, err := os.ReadFile(filepath.Join(root, "memory.stat")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if rest, found := strings.CutPrefix(line, "inactive_file "); found {
				if v, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64); err == nil && v > 0 {
					used = max(used-v, 0)
				}
			}
		}
	}
	const mb = 1024 * 1024
	if left := max(limit-used, 0) / mb; !h.MemOK || left < h.MemAvailableMB {
		h.MemAvailableMB, h.MemOK = left, true
	}
	if h.MemTotalMB == 0 || limit/mb < h.MemTotalMB {
		h.MemTotalMB = limit / mb
	}
	return h
}

// parseLoadavg is the 1-minute load average of a /proc/loadavg content.
func parseLoadavg(b string) (float64, bool) {
	f := strings.Fields(b)
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

// parseDarwinLoadavg is the 1-minute load average of a sysctl vm.loadavg value (struct loadavg: three
// fixed-point uint32 averages, padding, then the long scale; little endian on every macOS). Kept out of
// the darwin file so that it is tested on every system.
func parseDarwinLoadavg(b []byte) (float64, bool) {
	if len(b) < 24 {
		return 0, false
	}
	scale := binary.LittleEndian.Uint64(b[16:24])
	if scale == 0 {
		return 0, false
	}
	return float64(binary.LittleEndian.Uint32(b[0:4])) / float64(scale), true
}

// readHostLoad reads the host values of this system (startgate_<os>.go).
func readHostLoad() HostLoad {
	h := systemHostLoad()
	h.Cores = runtime.NumCPU()
	return h
}

// hostLoadNow is the host as the start gate sees it: m.hostLoad when set (tests), else the system's.
func (m *Manager) hostLoadNow() HostLoad {
	if m.hostLoad != nil {
		return m.hostLoad()
	}
	return readHostLoad()
}

// startGateHolds reports whether the start gate keeps queued job j from being claimed now, with running
// jobs of this agent running; it records or clears the wait in the job's row.
func (m *Manager) startGateHolds(j *store.Job, h HostLoad, running int, now time.Time) bool {
	c := m.Config()
	reason := ""
	if c.StartGateOn() {
		reason = c.startGateReason(h)
	}
	if reason == "" {
		if j.StartWait != "" || j.StartWaitSince != nil {
			// Forgotten with the cause: a later wait counts from its own start.
			if err := m.Store.SetStartWait(j.ID, "", now); err != nil && !errors.Is(err, store.ErrImmutable) {
				m.Log.Printf("job %s: clear start gate wait: %v", j.ID, err)
			}
			j.StartWait, j.StartWaitSince = "", nil
		}
		return false
	}
	// A start of the wait in the future is a clock that was set back: the wait counts from now.
	since := now.Truncate(time.Second)
	if j.StartWaitSince != nil && !j.StartWaitSince.After(now) {
		since = *j.StartWaitSince
	}
	maxWait := c.StartGateMaxWait()
	if running == 0 && now.Sub(since) >= maxWait {
		m.Log.Printf("job %s: start gate: %s; it waited %s and no job of this agent runs: started anyway", j.ID, reason,
			now.Sub(since).Round(time.Second))
		return false // the claim clears the wait
	}
	text := fmt.Sprintf("%s; waiting since %s, starts anyway after %s once no job of this agent runs", reason,
		since.UTC().Format(time.RFC3339), maxWait)
	if j.StartWait != text || j.StartWaitSince == nil || !j.StartWaitSince.Equal(since) {
		if j.StartWait == "" {
			m.Log.Printf("job %s: start gate: %s; it stays queued", j.ID, reason)
		}
		if err := m.Store.SetStartWait(j.ID, text, since); err != nil && !errors.Is(err, store.ErrImmutable) {
			m.Log.Printf("job %s: record start gate wait: %v", j.ID, err)
		}
		j.StartWait, j.StartWaitSince = text, &since
	}
	return true
}

// StartGateWaiting is the start gate's wait of a queued job as job_status and job_list show it ("" = none).
func StartGateWaiting(j *store.Job) string {
	if j.Status != store.StatusQueued || j.StartWait == "" {
		return ""
	}
	return startGateWaitPrefix + j.StartWait
}
