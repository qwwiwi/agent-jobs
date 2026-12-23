package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/qwwiwi/agent-jobs/internal/jobs"
)

func cmdFindings(args []string) error {
	if _, inJob := jobs.InsideJob(); inJob {
		return errors.New("findings are unavailable inside a job")
	}
	fs := flag.NewFlagSet("findings", flag.ContinueOnError)
	agent := agentFlag(fs)
	status := fs.String("status", "open", "finding status (or all)")
	source := fs.String("source", "", "dialogue, audit or checklist")
	asJSON := fs.Bool("json", false, "print findings as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return errors.New("findings takes no positional arguments")
	}
	m, err := open(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	rows, err := m.Findings(*status, *source)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(rows)
	}
	if len(rows) == 0 {
		fmt.Println("No findings.")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tSOURCE\tWORD\tSTATUS\tREPO\tREF")
	for _, f := range rows {
		fmt.Fprintf(w, "F%d\t%s\t%s\t%s\t%s\t%s\n", f.ID, f.Source, f.Word, f.Status, shown(f.Repo), shown(f.Ref))
		refs := []struct{ label, value string }{
			{"job", f.JobID}, {"commit", f.CommitSHA}, {"row", f.RowID}, {"milestone", f.MilestoneID}, {"note", f.Note},
		}
		for _, ref := range refs {
			if ref.value != "" {
				fmt.Fprintf(w, "  %s: %s\n", ref.label, shown(ref.value))
			}
		}
		if f.DueAt != nil {
			fmt.Fprintf(w, "  due: %s\n", f.DueAt.UTC().Format(time.RFC3339))
		}
		if f.Quote != "" {
			fmt.Fprintf(w, "  untrusted_quote: %q\n", shown(f.Quote))
		}
		if f.What != "" {
			fmt.Fprintf(w, "  untrusted_model_what: %q\n", shown(f.What))
		}
	}
	return w.Flush()
}

func cmdFinding(args []string) error {
	if _, inJob := jobs.InsideJob(); inJob {
		return errors.New("finding set is unavailable inside a job")
	}
	const usage = "usage: finding set --agent A <id> taken|kept|dismissed|open [--note T] [--ref R]"
	if len(args) == 0 || args[0] != "set" {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet("finding set", flag.ContinueOnError)
	agent := agentFlag(fs)
	note := fs.String("note", "", "triage note, required for dismissed")
	ref := fs.String("ref", "", "reference for the finding")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New(usage)
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(pos[0], "F"), 10, 64)
	if err != nil || id <= 0 {
		return errors.New("finding id must be positive (for example F12)")
	}
	m, err := open(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	f, err := m.SetFinding(id, pos[1], *note, *ref)
	if err != nil {
		return err
	}
	fmt.Printf("F%d %s\n", f.ID, f.Status)
	return nil
}

func cmdWatcher(args []string) error {
	if len(args) > 0 && args[0] == "run-now" {
		return cmdWatcherChecklistRunNow(args[1:])
	}
	if _, inJob := jobs.InsideJob(); inJob {
		if len(args) > 0 && args[0] == "run-now" {
			return errors.New("watcher run-now is unavailable inside a job")
		}
		return errors.New("watcher import is unavailable inside a job")
	}
	const usage = "usage: watcher import --agent A --input FILE [--read-through RFC3339]"
	const runUsage = "usage: watcher run-now --agent A --part dialogue [--dry-run]"
	if len(args) > 0 && args[0] == "run-now" {
		return cmdWatcherRunNow(args[1:])
	}
	if len(args) == 0 || args[0] != "import" {
		return errors.New(usage + "\n" + runUsage)
	}
	fs := flag.NewFlagSet("watcher import", flag.ContinueOnError)
	agent := agentFlag(fs)
	input := fs.String("input", "", "findings JSONL file")
	readThrough := fs.String("read-through", "", "mark journal entries through this RFC3339 time as read")
	pos, err := parse(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != 0 || *input == "" || *agent == "" {
		return errors.New(usage)
	}
	var through time.Time
	if *readThrough != "" {
		through, err = time.Parse(time.RFC3339, *readThrough)
		if err != nil {
			return errors.New("--read-through must be an RFC3339 timestamp")
		}
	}
	r, err := os.Open(*input)
	if err != nil {
		return err
	}
	defer r.Close()
	m, err := open(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	count, err := m.ImportFindings(r, through)
	if err != nil {
		return err
	}
	fmt.Printf("Imported %d findings.\n", count)
	return nil
}

func printWatcher(m *jobs.Manager) error {
	st, err := m.WatcherStatus()
	if err != nil || st == nil {
		return err
	}
	fmt.Println("watcher:")
	fmt.Printf("  parts: %s\n", strings.Join(st.Parts, ", "))
	fmt.Printf("  dialogue: %s\n", st.Dialogue)
	fmt.Printf("  stalled: %t\n", st.Stalled)
	if st.UnreadBytes == nil {
		fmt.Println("  unread bytes: unknown")
	} else {
		fmt.Printf("  unread bytes: %d\n", *st.UnreadBytes)
	}
	if st.DialogueInput != nil {
		fmt.Printf("  dialogue malformed lines: %d\n", st.DialogueInput.Malformed)
		fmt.Printf("  dialogue skipped files: %d\n", st.DialogueInput.Skipped)
	}
	if len(st.RepositoriesNotFresh) == 0 {
		fmt.Println("  repositories not fresh: none reported")
	} else {
		fmt.Printf("  repositories not fresh: %s\n", shown(strings.Join(st.RepositoriesNotFresh, ", ")))
	}
	for _, part := range st.Parts {
		pass := st.LastPass[part]
		if pass == nil {
			fmt.Printf("  %s last pass: none\n", part)
			continue
		}
		fmt.Printf("  %s last pass: %s %s\n", part, pass.StartedAt.Format(time.RFC3339), shown(pass.Result))
	}
	fmt.Println("  open findings by word:")
	if len(st.OpenFindingsByWord) == 0 {
		fmt.Println("    none")
	}
	for _, word := range []string{"request", "promise", "client-promise", "lost", "unjudged", "undeployed", "uncovered", "quiet"} {
		if n := st.OpenFindingsByWord[word]; n > 0 {
			fmt.Printf("    %s: %d\n", word, n)
		}
	}
	return nil
}
