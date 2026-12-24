package mcp

import (
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

// job_start records the session it was called from (the MCP server is that session's own process and
// finds its id in the environment), so the job-done line is due to that session; system_doctor says
// how the lines reach it.
func TestSessionDeliveryJobStartRecordsSession(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin // system_doctor probes the guard: it must not run this test binary
	cs := connect(t, mustServer(t, m))
	project := t.TempDir()
	t.Setenv(jobs.SessionEnvVar, "session-1")
	t.Setenv("CLAUDE_PROJECT_DIR", project)
	var started JobView
	call(t, cs, "job_start", startArgs(nil), &started)
	rec, err := m.Store.SessionDelivery(started.ID)
	if err != nil || rec == nil || rec.SessionID != "session-1" || rec.Cwd != project {
		t.Fatalf("record of the started job: %+v, %v", rec, err)
	}

	// Without a session id the project directory alone is recorded: delivery then goes by directory.
	t.Setenv(jobs.SessionEnvVar, "")
	call(t, cs, "job_start", startArgs(func(a map[string]any) { a["title"] = "second" }), &started)
	if rec, err := m.Store.SessionDelivery(started.ID); err != nil || rec == nil || rec.SessionID != "" || rec.Cwd != project {
		t.Fatalf("record without a session id: %+v, %v", rec, err)
	}

	t.Setenv(jobs.SessionEnvVar, "session-1")
	var doc SystemDoctorOutput
	call(t, cs, "system_doctor", map[string]any{}, &doc)
	if len(doc.Delivery) == 0 || !strings.Contains(strings.Join(doc.Delivery, "\n"), "session-1") {
		t.Fatalf("system_doctor delivery: %q", doc.Delivery)
	}
}
