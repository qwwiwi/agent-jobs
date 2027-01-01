package main

import (
	"strings"
	"testing"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func TestLandCLIRefusedInsideJob(t *testing.T) {
	t.Setenv(jobs.JobEnvVar, "test-job")
	for _, verb := range []string{"enqueue", "status", "retry", "stop"} {
		if reason := refuseInsideJob("land", []string{verb}); reason == "" {
			t.Fatalf("land %s was allowed inside a job", verb)
		}
	}
}

func TestLandCLIRejectsInvalidArguments(t *testing.T) {
	for _, args := range [][]string{{}, {"status"}, {"stop", "id", "--all"}, {"enqueue", "--row=0"}} {
		if err := cmdLand(args); err == nil || !strings.Contains(err.Error(), "land") {
			t.Fatalf("land %v = %v", args, err)
		}
	}
}
