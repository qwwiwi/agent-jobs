package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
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
	note := fs.String("note", "", "triage note (a dismissal needs an existing or supplied note)")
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
	var noteUpdate, refUpdate *string
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "note":
			noteUpdate = note
		case "ref":
			refUpdate = ref
		}
	})
	f, err := m.SetFinding(id, pos[1], noteUpdate, refUpdate)
	if err != nil {
		return err
	}
	fmt.Printf("F%d %s\n", f.ID, f.Status)
	return nil
}

const watcherRunNowSyntax = "watcher run-now --agent A [--part dialogue|audit|checklist] [--dry-run]"

func cmdWatcher(args []string) error {
	runNow := len(args) > 0 && args[0] == "run-now"
	if _, inJob := jobs.InsideJob(); inJob {
		if runNow {
			return errors.New("watcher run-now is unavailable inside a job")
		}
		return errors.New("watcher import is unavailable inside a job")
	}
	const usage = "usage: watcher import --agent A --input FILE [--read-through RFC3339]"
	if runNow {
		return cmdWatcherRunNow(args[1:])
	}
	if len(args) == 0 || args[0] != "import" {
		return errors.New(usage + "\n       " + watcherRunNowSyntax)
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

func cmdWatcherRunNow(args []string) error {
	fs := flag.NewFlagSet("watcher run-now", flag.ContinueOnError)
	agent := agentFlag(fs)
	part := fs.String("part", "", "part to run (default: all enabled parts)")
	dryRun := fs.Bool("dry-run", false, "preview findings without recording them")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: "+watcherRunNowSyntax)
		fs.PrintDefaults()
	}
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *agent == "" {
		return errors.New("usage: " + watcherRunNowSyntax)
	}
	switch *part {
	case "", "dialogue", "audit", "checklist":
	default:
		return errors.New("usage: " + watcherRunNowSyntax)
	}
	openState := open
	if *dryRun && *part == "audit" {
		openState = openReadOnly
	}
	m, err := openState(*agent)
	if err != nil {
		return err
	}
	defer m.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	runs, runErr := m.RunWatcherNow(ctx, *part, *dryRun)
	for _, run := range runs {
		runErr = errors.Join(runErr, printWatcherRun(run, *dryRun))
	}
	return runErr
}

func printWatcherRun(run jobs.WatcherRun, dryRun bool) error {
	switch run.Part {
	case "dialogue":
		if run.Dialogue == nil {
			_, err := fmt.Println("No settled, unread dialogue.")
			return err
		}
		return printJSON(run.Dialogue)
	case "audit":
		if dryRun {
			return printJSON(run.Audit)
		}
		_, err := fmt.Println("Audit pass")
		return err
	case "checklist":
		label := "Checklist pass"
		if dryRun {
			label = "Checklist dry run"
		}
		result := run.Checklist
		if _, err := fmt.Printf("%s · %d live rows · %d opened · %d resolved\n", label,
			result.Rows, len(result.Opened), result.Resolved); err != nil {
			return err
		}
		for _, f := range result.Opened {
			if _, err := fmt.Printf("  %s · %s · %s v%d · %s\n", f.Word,
				shown(f.Repo), shown(f.ChecklistID), f.ChecklistVersion, f.RowID); err != nil {
				return err
			}
		}
	}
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
	fmt.Printf("  dialogue skipped entries: %d\n", st.DialogueSkippedEntries)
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
