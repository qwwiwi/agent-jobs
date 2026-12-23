package mcp

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/store"
)

func TestFindingToolsOrchestratorOnly(t *testing.T) {
	orch, err := NewServer(RoleOrchestrator, Deps{Manager: newManager(t)})
	if err != nil {
		t.Fatal(err)
	}
	job, err := newServer(RoleJob, Deps{}, true)
	if err != nil {
		t.Fatal(err)
	}
	orchNames := toolNames(t, connect(t, orch))
	jobClient := connect(t, job)
	jobNames := toolNames(t, jobClient)
	for _, name := range []string{"finding_list", "finding_set"} {
		if !slices.Contains(orchNames, name) || slices.Contains(jobNames, name) {
			t.Errorf("%s visibility is wrong", name)
		}
		if err := callErr(t, jobClient, name, nil); !strings.Contains(err, "is not available to the job role") {
			t.Errorf("%s: %s", name, err)
		}
	}
}

func TestFindingSetToolPreservesOmittedFields(t *testing.T) {
	m := newManager(t)
	if err := m.Store.InitWatcher(); err != nil {
		t.Fatal(err)
	}
	id, err := m.Store.PutFinding(store.Finding{Source: "audit", Word: "lost", Key: "example"}, m.Now())
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(RoleOrchestrator, Deps{Manager: m})
	if err != nil {
		t.Fatal(err)
	}
	client := connect(t, server)
	var out FindingSetOutput
	call(t, client, "finding_set", map[string]any{
		"id": id, "status": "dismissed", "note": "reviewed", "ref": "item 7",
	}, &out)
	out = FindingSetOutput{}
	call(t, client, "finding_set", map[string]any{"id": id, "status": "open"}, &out)
	if f := out.Finding; f.Note != "reviewed" || f.Ref != "item 7" || f.Status != "open" {
		t.Fatalf("unexpected triage result: %+v", f)
	}
}

func TestWatcherSystemDoctorShowsAllParts(t *testing.T) {
	m := newManager(t)
	m.SelfBin = selfBin // system_doctor probes the guard through the agent-jobs binary.
	m.Cfg.Watcher.Enabled = true
	m.Cfg.Watcher.JournalDir = t.TempDir()
	m.Loc = time.UTC
	m.Now = func() time.Time { return time.Date(2026, 12, 1, 23, 0, 0, 0, time.UTC) }
	if err := m.Store.InitWatcher(); err != nil {
		t.Fatal(err)
	}
	pass := store.WatcherPass{Part: "dialogue", StartedAt: m.Now(), Result: "running"}
	id, err := m.Store.StartWatcherDialoguePass(pass)
	if err != nil {
		t.Fatal(err)
	}
	pass.ID, pass.Result = id, "ok"
	finished := m.Now()
	pass.FinishedAt = &finished
	if _, err := m.Store.FinishWatcherDialoguePass(pass, nil, nil, nil, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if !m.StartWatcher(t.Context()) {
		t.Fatal("watcher did not start")
	}
	m.WaitWatcher()
	server, err := NewServer(RoleOrchestrator, Deps{Manager: m})
	if err != nil {
		t.Fatal(err)
	}
	var out SystemDoctorOutput
	call(t, connect(t, server), "system_doctor", map[string]any{}, &out)
	if out.Watcher == nil {
		t.Fatalf("watcher missing from doctor: %v", out.Problems)
	}
	for _, part := range []string{"dialogue", "audit", "checklist"} {
		if p := out.Watcher.LastPass[part]; p == nil || p.FinishedAt == nil || p.ErrorClass != "" {
			t.Errorf("%s missing completed pass in doctor: %+v", part, p)
		}
	}
}
