package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func cmdWatcherChecklistRunNow(args []string) error {
	if _, inJob := jobs.InsideJob(); inJob {
		return errors.New("watcher run-now is unavailable inside a job")
	}
	fs := flag.NewFlagSet("watcher run-now", flag.ContinueOnError)
	agent := agentFlag(fs)
	part := fs.String("part", "", "watcher part to run")
	dryRun := fs.Bool("dry-run", false, "show checklist changes without recording them")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *agent == "" || *part != "checklist" {
		return errors.New("usage: watcher run-now --agent A --part checklist [--dry-run]")
	}
	m, err := open(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	result, err := m.RunWatcherChecklist(context.Background(), *dryRun)
	if err != nil {
		return err
	}
	label := "Checklist pass"
	if *dryRun {
		label = "Checklist dry run"
	}
	fmt.Printf("%s · %d live rows · %d opened · %d resolved\n", label, result.Rows, len(result.Opened), result.Resolved)
	for _, f := range result.Opened {
		fmt.Printf("  %s · %s · %s v%d · %s\n", f.Word, shown(f.Repo), shown(f.ChecklistID), f.ChecklistVersion, f.RowID)
	}
	return nil
}
