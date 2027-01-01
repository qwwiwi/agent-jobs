package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
	"github.com/qwwiwi/agent-jobs/internal/land"
)

const landUsage = "usage: agent-jobs land enqueue --repo PATH --branch NAME --head SHA --key KEY (--title TITLE | --job ID) [--row N] [--review ID]... [--merge] [--dry-run]\n" +
	"       agent-jobs land status ID [--json] | retry ID | retry --all | stop ID | stop --all"

func cmdLand(args []string) error {
	if len(args) == 0 {
		return errors.New(landUsage)
	}
	action := args[0]
	fs := flag.NewFlagSet("land "+action, flag.ContinueOnError)
	agent := agentFlag(fs)
	var req land.Request
	var dry, all bool
	var jobID string
	switch action {
	case "enqueue":
		fs.StringVar(&req.Repo, "repo", "", "source work tree")
		fs.StringVar(&req.Branch, "branch", "", "local source branch")
		fs.StringVar(&req.Head, "head", "", "full reviewed commit SHA")
		fs.StringVar(&req.Key, "key", "", "idempotency key")
		fs.StringVar(&req.Title, "title", "", "English PR title and squash subject")
		fs.StringVar(&jobID, "job", "", "use this job's title when --title is absent")
		fs.IntVar(&req.Row, "row", 0, "register row")
		fs.Func("review", "accepted review job ID (repeatable)", func(value string) error {
			req.Reviews = append(req.Reviews, value)
			return nil
		})
		fs.BoolVar(&req.Merge, "merge", false, "submit a squash merge after preflight")
		fs.BoolVar(&dry, "dry-run", false, "validate and show the request without enqueueing")
	case "status":
		fs.Bool("json", false, "print the landing record as JSON (default)")
	case "stop":
		fs.BoolVar(&all, "all", false, "stop unfinished landings for this agent")
	case "retry":
		fs.BoolVar(&all, "all", false, "reopen landing admission after stop --all")
	default:
		return errors.New(landUsage)
	}
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if action == "enqueue" || all {
		if len(pos) != 0 {
			return errors.New(landUsage)
		}

	} else if len(pos) != 1 {
		return errors.New(landUsage)
	}
	if action == "enqueue" {
		rowGiven := false
		fs.Visit(func(f *flag.Flag) { rowGiven = rowGiven || f.Name == "row" })
		if rowGiven && req.Row <= 0 {
			return errors.New("land: --row must be positive")
		}
		if req.Title == "" && jobID == "" {
			return errors.New("land: --title or --job is required")
		}
	}
	openState := open
	if dry || action == "status" {
		openState = openReadOnly
	}
	manager, err := openState(*agent)
	if err != nil {
		return err
	}
	defer manager.Close()
	executor := manager.LandExecutor()
	switch action {
	case "enqueue":
		if req.Title == "" {
			job, err := manager.Store.Get(jobID)
			if err != nil || job.Agent != manager.Agent {
				return errors.New("land: --job must name a job of this agent")
			}
			req.Title = job.Title
		}
		req.Session, req.Cwd = jobs.OriginFromEnv()
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		r, err := executor.Enqueue(ctx, req, dry)
		if err != nil {
			return err
		}
		if !dry {
			_, _ = jobs.KickDaemon(manager.StateDir)
		}
		return printJSON(r)
	case "status":
		r, err := manager.Store.LandGet(manager.Agent, pos[0])
		if err != nil {
			return err
		}
		return printJSON(r)
	case "retry":
		if all {
			if err := manager.Store.LandResumeAll(manager.Agent); err != nil {
				return err
			}
			fmt.Println("land: admission resumed")
			return nil
		}
		r, err := executor.Retry(pos[0])
		if err != nil {
			return err
		}
		_, _ = jobs.KickDaemon(manager.StateDir)
		return printJSON(r)
	case "stop":
		if all {
			err = manager.Store.LandStopAll(manager.Agent)
		} else {
			err = manager.StopLand(pos[0])
		}
		if err != nil {
			return err
		}
		_, _ = jobs.KickDaemon(manager.StateDir)
		if !all {
			r, err := manager.Store.LandGet(manager.Agent, pos[0])
			if err != nil {
				return err
			}
			if r.Reason != "" && (r.State == "stopped" || r.State == "merged_unverified") {
				fmt.Printf("land: %s\n", r.Reason)
				return nil
			}
			if r.State == "ready" || r.State == "done" {
				fmt.Printf("land: %s · %s\n", r.State, r.URL)
				return nil
			}
		}
		fmt.Println("land: stop requested; landing branches or PRs may remain, and a submitted merge may have reached the target")
		return nil
	}
	return errors.New(landUsage)
}
