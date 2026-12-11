package session

import (
	"slices"
	"time"

	"github.com/pomesaka/claude-deck/internal/store"
)

// StatusFromID parses the value returned by Status.ID. An ID this version does
// not know (a newer claude-deck wrote it) is StatusUnknown and false.
func StatusFromID(id string) (Status, bool) {
	for s, info := range statusInfo {
		if s != StatusUnknown && info.id == id {
			return s, true
		}
	}
	return StatusUnknown, false
}

// recordLocked converts the session to a store row. Caller must hold s.mu (read).
func (s *Session) recordLocked() store.Record {
	chain := make([]string, len(s.SessionChain))
	for i, id := range s.SessionChain {
		chain[i] = string(id)
	}
	r := store.Record{
		ID:             string(s.ID),
		Name:           s.Name,
		Alias:          s.Alias,
		ClaudeArgs:     slices.Clone(s.ClaudeArgs),
		Pinned:         s.Pinned,
		RepoPath:       s.RepoPath,
		RepoName:       s.RepoName,
		SubProjectDir:  s.SubProjectDir,
		SessionChain:   chain,
		ForkedFrom:     string(s.ForkedFrom),
		Status:         s.Status.ID(),
		FinishedAt:     copyTimePtr(s.FinishedAt),
		PID:            s.PID,
		ErrorMessage:   s.ErrorMessage,
		StatusReason:   s.StatusReason,
		WaitKind:       string(s.WaitKind),
		TerminalTitle:  s.TerminalTitle,
		BookmarkName:   s.BookmarkName,
		Prompt:         s.Prompt,
		PermissionMode: s.PermissionMode,
		StartedAt:      s.StartedAt,
		LastActivity:   s.LastActivity,
	}
	if s.Context != nil {
		r.ContextTokens = new(s.Context.UsedTokens)
		r.ContextWindow = new(s.Context.WindowTokens)
	}
	if s.Compactions != nil {
		r.Compactions = new(*s.Compactions)
	}
	r.ActiveAt = copyTimePtr(s.ActiveAt)
	r.LaunchedAt = copyTimePtr(s.LaunchedAt)
	isolationToRecord(&r, s.Isolation)
	return r
}

// newSessionFromRecord builds an in-memory session from a store row.
func newSessionFromRecord(r store.Record) *Session {
	s := &Session{
		ID:            DeckSessionID(r.ID),
		RepoPath:      r.RepoPath,
		RepoName:      r.RepoName,
		SubProjectDir: r.SubProjectDir,
		ForkedFrom:    RuntimeSessionID(r.ForkedFrom),
	}
	s.applyControlRecordLocked(r)
	s.applyProjectionRecordLocked(r)
	return s
}

// applyControlRecordLocked copies the fields that any process may write
// (CLI, hook commands, the pane's exit command) from the store row.
// Caller must hold s.mu (write) or own s exclusively.
func (s *Session) applyControlRecordLocked(r store.Record) {
	// store の行は deck セッションだけ。外部セッションを取り込むと、ここで Deck になる。
	s.Origin = OriginDeck
	s.Name = r.Name
	s.Alias = r.Alias
	s.ClaudeArgs = slices.Clone(r.ClaudeArgs)
	s.Pinned = r.Pinned
	s.Isolation = isolationFromRecord(r)
	s.SessionChain = s.SessionChain[:0]
	for _, id := range r.SessionChain {
		s.SessionChain = append(s.SessionChain, ClaudeSessionID(id))
	}
	if len(s.SessionChain) == 0 {
		s.SessionChain = nil
	}
	s.Status, _ = StatusFromID(r.Status)
	s.FinishedAt = copyTimePtr(r.FinishedAt)
	s.PID = r.PID
	s.ErrorMessage = r.ErrorMessage
	s.StatusReason = r.StatusReason
	s.WaitKind = WaitKind(r.WaitKind)
	s.Context = contextFromRecord(r.ContextTokens, r.ContextWindow)
	s.Compactions = nil
	if r.Compactions != nil {
		s.Compactions = new(*r.Compactions)
	}
	s.ActiveAt = copyTimePtr(r.ActiveAt)
	s.LaunchedAt = copyTimePtr(r.LaunchedAt)
}

// applyProjectionRecordLocked copies the fields the TUI projects from JSONL
// and jj. Only applied when a session first appears in memory: after that the
// TUI's in-memory values are newer than what it last wrote to the store.
func (s *Session) applyProjectionRecordLocked(r store.Record) {
	s.TerminalTitle = r.TerminalTitle
	s.BookmarkName = r.BookmarkName
	s.Prompt = r.Prompt
	s.PermissionMode = r.PermissionMode
	s.StartedAt = r.StartedAt
	s.LastActivity = r.LastActivity
}

// copyProjection copies the TUI-projected fields of src into r.
// An empty BookmarkName is not copied: the process that created the session
// writes it after the TUI may have loaded the row, and the TUI refreshes it only
// for running sessions, so an empty in-memory value means "not read", not "none".
func copyProjection(r *store.Record, src store.Record) {
	r.TerminalTitle = src.TerminalTitle
	if src.BookmarkName != "" {
		r.BookmarkName = src.BookmarkName
	}
	r.Prompt = src.Prompt
	r.PermissionMode = src.PermissionMode
	r.StartedAt = src.StartedAt
	r.LastActivity = src.LastActivity
}

func copyTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}
