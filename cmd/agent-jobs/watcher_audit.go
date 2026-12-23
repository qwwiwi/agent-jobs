package main

import (
	"context"
	"errors"
	"flag"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func cmdWatcherAuditRunNow(args []string) error {
	if _, inJob := jobs.InsideJob(); inJob {
		return errors.New("watcher run-now is unavailable inside a job")
	}
	fs := flag.NewFlagSet("watcher run-now", flag.ContinueOnError)
	agent := agentFlag(fs)
	part := fs.String("part", "audit", "watcher part")
	dry := fs.Bool("dry-run", false, "show candidate findings without recording them")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *agent == "" || *part != "audit" {
		return errors.New("usage: watcher run-now --agent A [--part audit] [--dry-run]")
	}
	openState := open
	if *dry {
		openState = openReadOnly
	}
	m, err := openState(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	rows, err := m.RunWatcherAudit(context.Background(), *dry)
	if err != nil {
		return err
	}
	if *dry {
		return printJSON(rows)
	}
	return printWatcher(m)
}
