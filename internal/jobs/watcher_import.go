package jobs

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/qwwiwi/agent-jobs/internal/store"
	"golang.org/x/sys/unix"
)

const watcherMaxLine = 1 << 20

// ImportFindings takes one JSON object per line. The exported untrusted field names round-trip and
// the plain quote/who/to/what names are accepted for migration.
func (m *Manager) ImportFindings(r io.Reader, readThrough time.Time) (int, error) {
	if _, inJob := InsideJob(); inJob {
		return 0, errors.New("watcher import is unavailable inside a job")
	}
	var findings []store.Finding
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, watcherMaxLine)
	for n := 1; scanner.Scan(); n++ {
		if len(strings.TrimSpace(scanner.Text())) == 0 {
			continue
		}
		f, err := parseImportedFinding(scanner.Bytes())
		if err != nil {
			return 0, fmt.Errorf("finding import line %d: %w", n, err)
		}
		findings = append(findings, f)
	}
	if err := scanner.Err(); err != nil {
		return 0, fmt.Errorf("read finding import: %w", err)
	}
	// A pass must not select entries before the import and commit results for those entries after it.
	unlock, err := m.watcherLock("watcher.lock")
	if err != nil {
		return 0, err
	}
	if unlock == nil {
		return 0, errors.New("watcher is running a pass; retry the import after it finishes")
	}
	defer unlock()
	marks, err := watcherImportReadMarks(m.Config().Watcher.JournalDir, readThrough)
	if err != nil {
		return 0, err
	}
	if err := m.initWatcher(); err != nil {
		return 0, err
	}
	return m.Store.ImportWatcher(findings, marks, m.Now())
}

func parseImportedFinding(line []byte) (store.Finding, error) {
	var raw struct {
		store.Finding
		Quote string `json:"quote"`
		Who   string `json:"who"`
		To    string `json:"to"`
		What  string `json:"what"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return store.Finding{}, errors.New("invalid finding JSON")
	}
	f := raw.Finding
	if !store.FindingSourceValid(f.Source) || !store.FindingStatusValid(f.Status) {
		return store.Finding{}, errors.New("invalid finding source or status")
	}
	f.Quote = RedactPrintable(firstWatcherText(f.Quote, raw.Quote), 400)
	f.Who = RedactPrintable(firstWatcherText(f.Who, raw.Who), 40)
	f.To = RedactPrintable(firstWatcherText(f.To, raw.To), 40)
	f.What = RedactPrintable(firstWatcherText(f.What, raw.What), 160)
	f.Note = RedactPrintable(f.Note, 300)
	f.Ref = RedactPrintable(f.Ref, 0)
	for _, id := range []*string{&f.Repo, &f.JobID, &f.CommitSHA, &f.MilestoneID, &f.RowID, &f.ChecklistID, &f.Entry, &f.Side} {
		*id = RedactPrintable(*id, 0)
	}
	if f.Key == "" {
		key, err := f.DeriveKey()
		if err != nil {
			return store.Finding{}, err
		}
		f.Key = key
	} else {
		f.Key = RedactPrintable(f.Key, 0)
	}
	return f, nil
}

func firstWatcherText(primary, fallback string) string {
	if primary != "" {
		return primary
	}
	return fallback
}

func watcherImportReadMarks(dir string, through time.Time) ([]store.WatcherReadEntry, error) {
	if through.IsZero() {
		return nil, nil
	}
	if dir == "" {
		return nil, errors.New("watcher import --read-through requires watcher.journal_dir")
	}
	fd, err := openDirNoFollow(unix.AT_FDCWD, dir)
	if err != nil {
		return nil, fmt.Errorf("open watcher journal: %w", err)
	}
	d := os.NewFile(uintptr(fd), dir)
	defer d.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&0o022 != 0 || int(st.Uid) != os.Geteuid() {
		return nil, errors.New("watcher journal directory must be owned by the daemon user and writable only by that user")
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	var marks []store.WatcherReadEntry
	for _, name := range names {
		day, ok := strings.CutSuffix(name, ".jsonl")
		if _, err := time.Parse(time.DateOnly, day); !ok || err != nil {
			continue
		}
		f, _, err := openWatcherFile(fd, name)
		if err != nil {
			return nil, fmt.Errorf("open watcher journal day %s: %w", day, err)
		}
		marks, err = appendWatcherReadMarks(marks, f, through)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("read watcher journal day %s: %w", day, err)
		}
	}
	return marks, nil
}

func appendWatcherReadMarks(marks []store.WatcherReadEntry, r io.Reader, through time.Time) ([]store.WatcherReadEntry, error) {
	// ReadSlice skips oversized lines without allocating in proportion to file size.
	reader := bufio.NewReaderSize(r, watcherMaxLine+1)
	for {
		line, readErr := reader.ReadSlice('\n')
		if errors.Is(readErr, bufio.ErrBufferFull) {
			for errors.Is(readErr, bufio.ErrBufferFull) {
				_, readErr = reader.ReadSlice('\n')
			}
		} else if len(line) <= watcherMaxLine {
			var entry struct {
				ID   string    `json:"id"`
				At   time.Time `json:"ts"`
				Role string    `json:"role"`
				Text *string   `json:"text"`
			}
			if json.Unmarshal(line, &entry) == nil && !entry.At.IsZero() && !entry.At.After(through) &&
				entry.ID != "" && utf8.RuneCountInString(entry.ID) <= 80 && !strings.ContainsFunc(entry.ID, func(r rune) bool {
				return !unicode.IsPrint(r)
			}) && (entry.Role == "owner" || entry.Role == "agent" || entry.Role == "other") &&
				entry.Text != nil && len(*entry.Text) <= 256<<10 {
				marks = append(marks, store.WatcherReadEntry{Key: entry.ID, Day: entry.At.UTC().Format(time.DateOnly)})
			}
		}
		if errors.Is(readErr, io.EOF) {
			return marks, nil
		}
		if readErr != nil {
			return nil, readErr
		}
	}
}
