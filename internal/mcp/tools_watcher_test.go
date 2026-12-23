package mcp

import (
	"slices"
	"strings"
	"testing"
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
