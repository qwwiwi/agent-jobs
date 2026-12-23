package jobs

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

type dialogueEntry struct {
	ID        string    `json:"id"`
	At        time.Time `json:"ts"`
	Side      string    `json:"side"`
	Text      string    `json:"text"`
	Truncated bool      `json:"truncated,omitempty"`
	edit      bool
	offset    int
	remaining bool
	digest    string
}

type dialogueInputStats struct {
	Malformed int `json:"malformed_lines"`
	Skipped   int `json:"skipped_files"`
}

type dialogueInput struct {
	dir, agent string
	journal    bool
	channel    *WatcherChannelConfig
	// A hashed project folder can share its prefix with another project. Require a matching cwd.
	expectedCWD string
	readFrom    time.Time
}

func (in dialogueInput) read(ctx context.Context, include func(dialogueEntry) bool) ([]dialogueEntry, dialogueInputStats, error) {
	var stats dialogueInputStats
	fd, err := openDirNoFollow(unix.AT_FDCWD, in.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, stats, nil
	}
	if err != nil {
		return nil, stats, err
	}
	dir := os.NewFile(uintptr(fd), in.dir)
	defer dir.Close()
	if in.journal {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return nil, stats, err
		}
		if st.Mode&0o022 != 0 || !watcherFileOwned(st.Uid) {
			return nil, stats, errors.New("watcher journal directory must be owned by the daemon user and writable only by that user")
		}
	}
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, stats, err
	}
	slices.Sort(names)
	var entries []dialogueEntry
	index := make(map[string]int)
	for _, name := range names {
		day, ok := strings.CutSuffix(name, ".jsonl")
		if !ok {
			continue
		}
		if _, err := time.Parse(time.DateOnly, day); in.journal && err != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, stats, err
		}
		f, st, err := openWatcherFile(fd, name)
		if err != nil {
			stats.Skipped++
			continue
		}
		if !in.journal && time.Unix(st.Mtim.Sec, st.Mtim.Nsec).Before(in.readFrom) {
			_ = f.Close()
			continue
		}
		found, malformed, err := in.readFile(ctx, f, include)
		_ = f.Close()
		if ctx.Err() != nil {
			return nil, stats, ctx.Err()
		}
		if err != nil {
			stats.Skipped++
			continue
		}
		stats.Malformed += malformed
		for _, entry := range found {
			if i, ok := index[entry.ID]; ok {
				if entry.edit && !entry.At.Before(entries[i].At) {
					entries[i] = entry
				}
				continue
			}
			index[entry.ID] = len(entries)
			entries = append(entries, entry)
		}
	}
	return entries, stats, nil
}

func (in dialogueInput) readFile(ctx context.Context, f *os.File, include func(dialogueEntry) bool) ([]dialogueEntry, int, error) {
	before, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	hash := sha256.New()
	snapshot := io.NewSectionReader(f, 0, before.Size())
	reader := bufio.NewReaderSize(io.TeeReader(snapshot, hash), watcherMaxLine+2)
	var entries []dialogueEntry
	var hasOrigin, hasCWD bool
	malformed := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		line, readErr := reader.ReadSlice('\n')
		tooLong := errors.Is(readErr, bufio.ErrBufferFull)
		for errors.Is(readErr, bufio.ErrBufferFull) {
			if err := ctx.Err(); err != nil {
				return nil, 0, err
			}
			_, readErr = reader.ReadSlice('\n')
		}
		// A complete JSON value can end at EOF. Ignore a partial tail until the writer finishes it.
		if tooLong || len(line) > watcherMaxLine+1 {
			malformed++
		} else if readErr == nil || errors.Is(readErr, io.EOF) && json.Valid(line) {
			var entry dialogueEntry
			if in.journal {
				entry = parseDialogueJournal(line)
				if entry.ID == "" {
					malformed++
				}
			} else {
				var record dialogueTranscriptRecord
				err := json.Unmarshal(line, &record)
				hasOrigin = hasOrigin || len(record.Origin) > 0 || len(record.Attachment.Origin) > 0
				if err != nil {
					malformed++
				} else {
					hasCWD = hasCWD || record.CWD == in.expectedCWD
					entry = record.entry(in.agent, in.channel)
				}
			}
			if entry.ID != "" && (include == nil || include(entry)) {
				entries = append(entries, entry)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, 0, readErr
		}
	}
	if err := checkDialogueSnapshot(ctx, f, before, snapshot, hash.Sum(nil)); err != nil {
		return nil, 0, err
	}
	if in.expectedCWD != "" && !hasCWD {
		return nil, 0, errors.New("transcript project does not match the orchestrator directory")
	}
	if hasOrigin {
		entries = slices.DeleteFunc(entries, func(entry dialogueEntry) bool { return entry.Side == "legacy" })
	} else {
		for i := range entries {
			if entries[i].Side == "legacy" {
				entries[i].Side = dialogueHumanSide(entries[i].Text, in.agent)
			}
		}
	}
	return entries, malformed, nil
}

func checkDialogueSnapshot(ctx context.Context, f *os.File, before os.FileInfo, snapshot *io.SectionReader, digest []byte) error {
	after, err := f.Stat()
	if err != nil {
		return err
	}
	read, _ := snapshot.Seek(0, io.SeekCurrent)
	changed := errors.New("dialogue file changed while being read")
	if read != before.Size() || after.Size() < before.Size() {
		return changed
	}
	if after.Size() == before.Size() {
		if !after.ModTime().Equal(before.ModTime()) {
			return changed
		}
		return nil
	}
	// A regular append is fine. Verify the original prefix when the file grew so copy-truncate
	// followed by new writes cannot contribute a mixture of the old and new records.
	if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
		return err
	}
	hash := sha256.New()
	for left := before.Size(); left > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.CopyN(hash, snapshot, min(left, 1<<20))
		if err != nil {
			return changed
		}
		left -= n
	}
	if !slices.Equal(hash.Sum(nil), digest) {
		return changed
	}
	return nil
}

func parseDialogueJournal(line []byte) dialogueEntry {
	var record struct {
		ID   string    `json:"id"`
		At   time.Time `json:"ts"`
		Role string    `json:"role"`
		Text *string   `json:"text"`
		Edit bool      `json:"edit"`
	}
	if json.Unmarshal(line, &record) != nil || !validDialogueID(record.ID) || record.At.IsZero() ||
		record.Text == nil || len(*record.Text) > 256<<10 {
		return dialogueEntry{}
	}
	switch record.Role {
	case "owner", "agent", "other":
		return dialogueEntry{ID: record.ID, At: record.At, Side: record.Role, Text: *record.Text, edit: record.Edit}
	default:
		return dialogueEntry{}
	}
}

func validDialogueID(id string) bool {
	return id != "" && utf8.RuneCountInString(id) <= 80 && !strings.ContainsFunc(id, func(r rune) bool {
		return !unicode.IsPrint(r)
	})
}

type dialogueTranscriptRecord struct {
	Type      string          `json:"type"`
	ID        string          `json:"uuid"`
	Timestamp json.RawMessage `json:"timestamp"`
	CWD       string          `json:"cwd"`
	Origin    json.RawMessage `json:"origin"`
	Meta      bool            `json:"isMeta"`
	Sidechain bool            `json:"isSidechain"`
	Summary   bool            `json:"isCompactSummary"`
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Attachment struct {
		Type        string          `json:"type"`
		CommandMode string          `json:"commandMode"`
		Origin      json.RawMessage `json:"origin"`
		Prompt      json.RawMessage `json:"prompt"`
	} `json:"attachment"`
}

type dialogueContentBlock struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Name  string `json:"name"`
	Input struct {
		Text string `json:"text"`
	} `json:"input"`
}

func (r dialogueTranscriptRecord) entry(agent string, channel *WatcherChannelConfig) dialogueEntry {
	if !validDialogueID(r.ID) || r.Sidechain || r.Summary {
		return dialogueEntry{}
	}
	var at time.Time
	if json.Unmarshal(r.Timestamp, &at) != nil || at.IsZero() {
		return dialogueEntry{}
	}
	content, origin := r.Message.Content, r.Origin
	switch r.Type {
	case "assistant", "user":
	case "attachment":
		if r.Attachment.Type != "queued_command" || r.Attachment.CommandMode != "prompt" {
			return dialogueEntry{}
		}
		content, origin = r.Attachment.Prompt, r.Attachment.Origin
	default:
		return dialogueEntry{}
	}

	text, plain := dialogueTranscriptText(content, r.Type == "assistant", channel)
	if strings.TrimSpace(text) == "" {
		return dialogueEntry{}
	}
	entry := dialogueEntry{ID: r.ID, At: at, Text: text}
	if r.Type == "assistant" {
		if r.Meta {
			return dialogueEntry{}
		}
		entry.Side = "agent"
		return entry
	}

	var from struct{ Kind, Server string }
	if len(origin) != 0 && json.Unmarshal(origin, &from) != nil {
		return dialogueEntry{}
	}
	switch {
	case from.Kind == "task-notification":
		entry.Side = "system"
	case from.Kind == "channel":
		entry.Side = "other"
		if channel != nil && from.Server == channel.Server && dialogueChannelSender(text, channel) {
			entry.Side = "owner"
		}
	case !r.Meta && from.Kind == "human":
		entry.Side = dialogueHumanSide(text, agent)
	case !r.Meta && len(origin) == 0 && plain:
		entry.Side = "legacy"
	default:
		return dialogueEntry{}
	}
	return entry
}

func dialogueTranscriptText(content json.RawMessage, assistant bool, channel *WatcherChannelConfig) (string, bool) {
	var plain *string
	if json.Unmarshal(content, &plain) == nil && plain != nil && !assistant {
		return *plain, true
	}
	var blocks []dialogueContentBlock
	if json.Unmarshal(content, &blocks) != nil {
		return "", false
	}
	var text []string
	for _, block := range blocks {
		switch {
		case !assistant && block.Type == "tool_result":
			return "", false
		case block.Type == "text":
			text = append(text, block.Text)
		case assistant && block.Type == "tool_use" && channel != nil && block.Name == "mcp__"+channel.Server+"__reply":
			text = append(text, block.Input.Text)
		}
	}
	return strings.Join(text, "\n"), false
}

func dialogueHumanSide(text, agent string) string {
	switch {
	case strings.HasPrefix(text, "[jobs:"),
		strings.HasPrefix(text, "[agent-jobs]"),
		agent != "" && strings.HasPrefix(text, "["+agent+":"):
		return "system"
	default:
		return "owner"
	}
}

func dialogueChannelSender(text string, channel *WatcherChannelConfig) bool {
	if !strings.HasPrefix(text, "<channel ") {
		return false
	}
	token, err := xml.NewDecoder(strings.NewReader(text)).Token()
	tag, ok := token.(xml.StartElement)
	if err != nil || !ok || tag.Name.Local != "channel" || tag.Name.Space != "" {
		return false
	}
	var user string
	seen := make(map[string]bool)
	for _, attr := range tag.Attr {
		if attr.Name.Space != "" || seen[attr.Name.Local] {
			return false
		}
		seen[attr.Name.Local] = true
		if attr.Name.Local == "user_id" {
			user = attr.Value
		}
	}
	return user == channel.UserID
}
