package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

const doctorUsage = "usage: agent-jobs doctor [--fix] [--json] --agent A | agent-jobs doctor procs --agent A [--kill] [--json]"

// cmdDoctorFix is `agent-jobs doctor [--fix] [--json] --agent A`: what is installed twice (by hand and
// by the plugin); --fix removes the hand-installed copies that are provably ours.
func cmdDoctorFix(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	agent := agentFlag(fs)
	fix := fs.Bool("fix", false, "remove the hand-installed entries the plugin now provides (a backup is written next to each file)")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	rest, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return errors.New(doctorUsage)
	}
	m, err := open(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	env, err := m.DoctorFixEnv()
	if err != nil {
		return err
	}
	processLimit := m.Config().ProcessLimitCheck()
	return doctorFix(env, *fix, *asJSON, os.Stdout, &processLimit)
}

// doctorFix prints the report; with fix it first shows the plan, then changes the files and prints what
// it did. It returns an error when --fix was asked for and something was refused.
func doctorFix(env jobs.DoctorFixEnv, fix, asJSON bool, w io.Writer, processLimit *jobs.Check) error {
	plan := jobs.DoctorFix(env, false)
	rep := plan
	todo := plan.Removable + len(plan.Binaries.Removable)
	if fix && (todo > 0 || !plan.Plugin.Proven) {
		if !asJSON && todo > 0 {
			fmt.Fprintln(w, "planned change:")
			printDoctorFixBody(w, plan, env.Agent)
			fmt.Fprintln(w, "result:")
		}
		rep = jobs.DoctorFix(env, true)
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(struct {
			jobs.DoctorFixReport
			ProcessLimit *jobs.Check `json:"process_limit,omitempty"`
		}{rep, processLimit}); err != nil {
			return err
		}
	} else {
		if processLimit != nil {
			fmt.Fprintln(w, "job process limit:", processLimit.Detail)
		}
		printDoctorFix(w, rep, env.Agent, fix)
	}
	if !fix {
		return nil
	}
	if rep.Refused != "" {
		return errors.New(rep.Refused)
	}
	refused := 0
	for _, f := range rep.Files {
		if f.Refused != "" {
			refused++
		}
	}
	if refused > 0 {
		return fmt.Errorf("%d files were not fixed (see above)", refused)
	}
	return nil
}

// plural returns "1 entry" or "n entries".
func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// printDoctorFixBody prints the plugin's state, every file with its entries and the old binaries; it
// returns the number of entries left for a look by hand.
func printDoctorFixBody(w io.Writer, rep jobs.DoctorFixReport, agent string) (review int) {
	if p := rep.Plugin; p.Proven {
		fmt.Fprintf(w, "plugin: %s %s, installed and enabled (%s)\n", shown(p.ID), shown(p.Version), shown(p.EnabledIn))
		if p.NotServing != "" {
			fmt.Fprintf(w, "  but it does not serve agent %s in a session here: %s\n", shown(agent), shown(p.NotServing))
		}
	} else {
		fmt.Fprintf(w, "plugin: not proven installed and enabled: %s\n", shown(p.Reason))
	}
	for _, f := range rep.Files {
		fmt.Fprintf(w, "%s (%s)\n", shown(f.Path), f.Scope)
		if f.Refused != "" {
			fmt.Fprintf(w, "  not fixed: %s\n", shown(f.Refused))
		}
		for _, e := range f.Entries {
			if e.Action == "review" {
				review++
			}
			fmt.Fprintf(w, "  %-7s %s  %s\n          %s\n", e.Action, shown(e.Where), shown(e.Text), shown(e.Reason))
		}
		if f.Backup != "" {
			fmt.Fprintf(w, "  backup: %s\n", shown(f.Backup))
		}
	}
	if b := rep.Binaries; b.Dir != "" && (len(b.Removable)+len(b.Removed)+len(b.Kept) > 0 || b.Note != "") {
		fmt.Fprintf(w, "old versions of the plugin's binary (%s)\n", shown(b.Dir))
		for _, list := range []struct {
			action string
			paths  []string
		}{{"remove", b.Removable}, {"removed", b.Removed}, {"keep", b.Kept}} {
			for _, p := range list.paths {
				fmt.Fprintf(w, "  %-7s %s\n", list.action, shown(p))
			}
		}
		if b.Note != "" {
			fmt.Fprintf(w, "  note: %s\n", shown(b.Note))
		}
	}
	return review
}

// printDoctorFix prints the report for a person: the body, then one line that says what to do next.
func printDoctorFix(w io.Writer, rep jobs.DoctorFixReport, agent string, fixed bool) {
	review := printDoctorFixBody(w, rep, agent)
	byHand := ""
	if review > 0 {
		byHand = fmt.Sprintf(" %s to check by hand (review, above); doctor does not touch them.", plural(review, "entry", "entries"))
	}
	switch {
	case rep.Removed > 0 || len(rep.Binaries.Removed) > 0:
		fmt.Fprintf(w, "doctor: %s removed", plural(rep.Removed, "entry", "entries"))
		if n := len(rep.Binaries.Removed); n > 0 {
			fmt.Fprintf(w, ", %s of the binary removed", plural(n, "old version", "old versions"))
		}
		fmt.Fprintf(w, ". To undo, copy a backup over its file.%s\n", byHand)
	case rep.Removable > 0:
		verb := "is"
		if rep.Removable > 1 {
			verb = "are"
		}
		if fixed {
			fmt.Fprintf(w, "doctor: %s still installed twice: not fixed, see above.%s\n", plural(rep.Removable, "entry", "entries"), byHand)
			return
		}
		fmt.Fprintf(w, "doctor: %s %s installed twice (remove, above). `agent-jobs doctor --fix --agent %s` removes them and writes a backup next to each file first.%s\n",
			plural(rep.Removable, "entry", "entries"), verb, shown(agent), byHand)
	case len(rep.Binaries.Removable) > 0:
		fmt.Fprintf(w, "doctor: nothing is installed twice; `agent-jobs doctor --fix --agent %s` removes the old versions of the binary listed above.%s\n", shown(agent), byHand)
	default:
		fmt.Fprintf(w, "doctor: nothing is installed twice that doctor can remove.%s\n", byHand)
	}
}
