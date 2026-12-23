package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os/signal"
	"syscall"
)

func cmdWatcherRunNow(args []string) error {
	fs := flag.NewFlagSet("watcher run-now", flag.ContinueOnError)
	agent := agentFlag(fs)
	part := fs.String("part", "dialogue", "watcher part to run")
	dryRun := fs.Bool("dry-run", false, "show verified proposals without storing findings or read marks")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *agent == "" || *part != "dialogue" {
		return errors.New("usage: watcher run-now --agent A --part dialogue [--dry-run]")
	}
	m, err := open(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	result, err := m.RunWatcherDialogueNow(ctx, *dryRun)
	if err != nil {
		return err
	}
	if result == nil {
		fmt.Println("No settled, unread dialogue.")
		return nil
	}
	return printJSON(result)
}
