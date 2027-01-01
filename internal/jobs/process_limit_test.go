package jobs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestScopeArgvSetsDefaultTasksMax(t *testing.T) {
	argv := (Config{}).jobScopeArgv("agent-jobs-test-job.scope", "test", time.Second)
	if !slices.Contains(argv, "--property=TasksMax=2000") {
		t.Fatalf("scope command has no default TasksMax: %q", argv)
	}
	cfg, err := parseConfig(t.TempDir(), []byte(`{"job_tasks_max":48}`))
	if err != nil {
		t.Fatal(err)
	}
	if argv := cfg.jobScopeArgv("agent-jobs-test-job.scope", "test", time.Second); !slices.Contains(argv, "--property=TasksMax=48") {
		t.Fatalf("scope command ignores configured TasksMax: %q", argv)
	}
}

func TestProcessLimitConfigRejectsNegative(t *testing.T) {
	_, err := parseConfig(t.TempDir(), []byte(`{"job_tasks_max":-1}`))
	if err == nil || !strings.Contains(err.Error(), "job_tasks_max") {
		t.Fatalf("negative job_tasks_max: got %v, want a config error", err)
	}
}

func TestProcessLimitInDoneLine(t *testing.T) {
	line := DoneLine(&store.Job{Status: store.StatusFailed, Error: "killed: process limit (job_tasks_max=48); scope cleanup note"}, 0)
	if !strings.HasSuffix(line, " · killed: process limit (job_tasks_max=48)") {
		t.Fatalf("job-done line omits the process limit: %s", line)
	}
}

func TestProcessLimitKernelCounter(t *testing.T) {
	oldRoot := cgroupRoot
	cgroupRoot = t.TempDir()
	t.Cleanup(func() { cgroupRoot = oldRoot })
	const scope = "/app.slice/agent-jobs-test-job.scope"
	dir := filepath.Join(cgroupRoot, scope)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("pids.events", "max 1\n")
	write("pids.max", "max\n")
	if readProcessLimit(scope) != nil {
		t.Fatal("an unlimited scope reports a hit")
	}
	write("pids.max", "48\n")
	if got := readProcessLimit(scope); got == nil || *got != (processLimitEvent{Count: 1, Max: 48}) {
		t.Fatalf("fallback event = %+v, want one refusal at 48 tasks", got)
	}
	write("pids.events.local", "max 0\n")
	if readProcessLimit(scope) != nil {
		t.Fatal("a descendant's limit was treated as the scope's limit")
	}
	write("pids.events.local", "max 3\n")
	if got := readProcessLimit(scope); got == nil || *got != (processLimitEvent{Count: 3, Max: 48}) {
		t.Fatalf("local event = %+v, want three refusals at 48 tasks", got)
	}
}

func TestCollectProcessLimit(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cgroups are Linux")
	}
	for _, phase := range []string{"wrapper present", "wrapper gone"} {
		t.Run(phase, func(t *testing.T) {
			m := newManager(t)
			fakeSystemctl(t)()
			job := scopedRow(t, m)
			pid := 1 << 30 // Outside Linux's PID range.
			if phase == "wrapper present" {
				pid = os.Getpid()
			}
			if err := m.Store.SetPID(job.ID, job.LaunchToken, pid, 1<<30); err != nil {
				t.Fatal(err)
			}
			oldProc, oldLookup := procRoot, userManagerUnitCgroup
			procRoot = t.TempDir()
			t.Cleanup(func() { procRoot, userManagerUnitCgroup = oldProc, oldLookup })
			manager := "/user@" + strconv.Itoa(os.Getuid()) + ".service"
			userManagerUnitCgroup = func(int) (string, error) { return manager, nil }
			scope := manager + "/app.slice/" + job.ScopeUnit
			files := map[string]string{
				filepath.Join(cgroupRoot, scope, "pids.max"):    "48\n",
				filepath.Join(cgroupRoot, scope, "pids.events"): "max 1\n",
			}
			if phase == "wrapper present" {
				files[filepath.Join(procRoot, strconv.Itoa(pid), "cgroup")] = "0::" + scope + "/child\n"
			}
			for file, body := range files {
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "wrapper gone" {
				m.Now = func() time.Time { return jobDeadline(job).Add(time.Second) }
			}
			if err := m.collect(); err != nil {
				t.Fatal(err)
			}
			got := get(t, m, job.ID)
			if phase == "wrapper present" {
				if got.Status != store.StatusRunning {
					t.Fatalf("living job became %s after a denied fork: %q", got.Status, got.Error)
				}
				return
			}
			if got.Status != store.StatusFailed || !strings.HasPrefix(got.Error, "killed: process limit (job_tasks_max=48)") || got.ScopePending {
				t.Fatalf("got %s, error %q, scope pending %v", got.Status, got.Error, got.ScopePending)
			}
		})
	}
}

func TestCollectSuccessfulProcessLimit(t *testing.T) {
	m := newManager(t)
	fakeSystemctl(t)()
	job := scopedRow(t, m)
	res := StreamResult{Completed: true, Found: true, Subtype: "success", ReportPresent: true,
		ProcessLimit: &processLimitEvent{Count: 3, Max: 48}}
	if err := recordResult(m.JobDir(job.ID), job.LaunchToken, res); err != nil {
		t.Fatal(err)
	}
	m.collectExited(job, res.ExitCode, 1, m.Now())
	got := get(t, m, job.ID)
	if line := m.DoneLineFor(got); got.Status != store.StatusSucceeded || !strings.Contains(line, "hit the process limit 3 times (job_tasks_max=48)") {
		t.Fatalf("got %s, line %s", got.Status, line)
	}
}

func TestCollectStoredProcessLimit(t *testing.T) {
	m := newManager(t)
	fakeSystemctl(t)()
	job := scopedRow(t, m)
	res := StreamResult{Completed: true, ExitCode: 127, ProcessLimitHit: true}
	if err := recordResult(m.JobDir(job.ID), job.LaunchToken, res); err != nil {
		t.Fatal(err)
	}
	m.collectExited(job, res.ExitCode, 1, m.Now())
	got := get(t, m, job.ID)
	if got.Status != store.StatusFailed || !strings.HasPrefix(got.Error, "killed: process limit") {
		t.Fatalf("got %s, error %q", got.Status, got.Error)
	}
}

func TestDoctorProcessLimitCheck(t *testing.T) {
	oldProbe := probeJobProcessLimit
	t.Cleanup(func() { probeJobProcessLimit = oldProbe })
	t.Setenv("AGENT_JOBS_CGROUP_SCOPE", "")
	probeJobProcessLimit = func(Config) error {
		return errors.New("no user bus")
	}
	if check := (Config{}).ProcessLimitCheck(); check.OK || !strings.Contains(check.Detail, "no process cap") {
		t.Fatalf("without scopes: %+v", check)
	}
	probeJobProcessLimit = func(Config) error { return nil }
	if check := (Config{CgroupScope: ScopeOff}).ProcessLimitCheck(); check.OK || !strings.Contains(check.Detail, "no process cap") {
		t.Fatalf("scopes off: %+v", check)
	}
	if check := (Config{JobTasksMax: 48}).ProcessLimitCheck(); !check.OK || !strings.Contains(check.Detail, "TasksMax=48") {
		t.Fatalf("with scopes: %+v", check)
	}
}
