package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pomesaka/claude-deck/internal/agentruntime"
	"github.com/pomesaka/claude-deck/internal/jj"
	"github.com/pomesaka/claude-deck/internal/store"
	"github.com/pomesaka/claude-deck/internal/usage"
)

// fakeBackend stands in for tmux. Each started session gets a "window" with a PID.
type fakeBackend struct {
	mu      sync.Mutex
	windows map[DeckSessionID]int
	nextPID int
	started []ProcessStartOpts
	// startErr, when set, fails every StartProcess from then on.
	startErr error
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{windows: map[DeckSessionID]int{}, nextPID: 1000}
}

func (b *fakeBackend) StartProcess(id DeckSessionID, opts ProcessStartOpts) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.startErr != nil {
		return 0, b.startErr
	}
	b.nextPID++
	b.windows[id] = b.nextPID
	b.started = append(b.started, opts)
	return b.nextPID, nil
}

func (b *fakeBackend) StopProcess(id DeckSessionID, _ int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.windows, id)
	return nil
}

func (b *fakeBackend) IsActive(id DeckSessionID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.windows[id]
	return ok
}

func (b *fakeBackend) LiveSessions() (map[DeckSessionID]int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[DeckSessionID]int, len(b.windows))
	for id, pid := range b.windows {
		out[id] = pid
	}
	return out, nil
}

func (b *fakeBackend) KillWindows(ids []DeckSessionID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range ids {
		delete(b.windows, id)
	}
	return nil
}

func (b *fakeBackend) Focus(DeckSessionID) error { return nil }
func (b *fakeBackend) EnsurePreview() error      { return nil }
func (b *fakeBackend) RestartPreview() error     { return nil }
func (b *fakeBackend) FocusPreview() error       { return nil }
func (b *fakeBackend) KillPreview() error        { return nil }

// newTestManager builds a Manager on a temporary store and a fake backend,
// without touching tmux or the user's data directory.
func newTestManager(t *testing.T) (*Manager, *fakeBackend) {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	be := newFakeBackend()
	m := &Manager{
		sessions:       make(map[DeckSessionID]*Session),
		store:          st,
		backend:        be,
		usage:          usage.NewReader(t.TempDir()),
		ctx:            context.Background(),
		config:         ManagerConfig{DataDir: dataDir, MaxSessions: 30, ClaudeCommand: "claude"},
		notifyCh:       make(chan struct{}, 1),
		pendingChanges: make(map[DeckSessionID]bool),
	}
	return m, be
}

// otherProcess opens a second handle on the manager's store, standing in for
// the CLI or a hook command running in another process.
func otherProcess(t *testing.T, m *Manager) *store.Store {
	t.Helper()
	st, err := store.Open(m.config.DataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func mustGet(t *testing.T, st *store.Store, id DeckSessionID) store.Record {
	t.Helper()
	r, err := st.Get(string(id))
	if err != nil {
		t.Fatalf("store.Get(%s): %v", id, err)
	}
	return r
}

func createPlainSession(t *testing.T, m *Manager) *Session {
	t.Helper()
	dir := t.TempDir()
	sess, err := m.CreateSession(context.Background(), dir, dir, nil, "", nil)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return sess
}

// The first prompt reaches the agent as its last argument, after the plugin
// and project arguments, and is not stored. Without one there is no "--".
func TestStartSession_PassesPrompt(t *testing.T) {
	launches := []struct {
		name  string
		start func(t *testing.T, m *Manager, prompt string) (*Session, error)
	}{
		{"create", func(t *testing.T, m *Manager, prompt string) (*Session, error) {
			dir := t.TempDir()
			return m.CreateSession(context.Background(), dir, dir, nil, prompt, nil)
		}},
		{"fork", func(t *testing.T, m *Manager, prompt string) (*Session, error) {
			useFakeJJ(t, m, false)
			src := createPlainSession(t, m)
			if err := RecordSessionStart(m.store, src.ID, "ctx-1", SourceStartup); err != nil {
				t.Fatalf("RecordSessionStart: %v", err)
			}
			m.Reload()
			return m.ForkSession(context.Background(), src.ID, prompt, nil)
		}},
	}
	for _, launch := range launches {
		for _, prompt := range []string{"hi", ""} {
			t.Run(fmt.Sprintf("%s prompt=%q", launch.name, prompt), func(t *testing.T) {
				m, be := newTestManager(t)
				m.config.PluginDir = "/data/plugin"
				m.config.ProjectArgsFunc = func(string) []string { return []string{"--verbose"} }
				sess, err := launch.start(t, m, prompt)
				if err != nil {
					t.Fatalf("start: %v", err)
				}
				args := be.started[len(be.started)-1].Args
				if prompt == "" {
					if slices.Contains(args, "--") {
						t.Errorf("args %q have -- without a prompt", args)
					}
				} else if n := len(args); n < 2 || args[n-2] != "--" || args[n-1] != prompt {
					t.Errorf("args %q do not end with -- %q", args, prompt)
				}
				if got := mustGet(t, m.store, sess.ID).Prompt; got != "" {
					t.Errorf("stored prompt = %q, want none", got)
				}
			})
		}
	}
}

// A session's own args reach each of its launches, read from the store at the
// launch, after the project's and before the prompt; a fork does not take its
// source's.
func TestStartSession_ClaudeArgs(t *testing.T) {
	// started is a session started with args and a conversation, ready to stop and resume.
	started := func(t *testing.T, m *Manager, args []string) *Session {
		t.Helper()
		dir := t.TempDir()
		sess, err := m.CreateSession(context.Background(), dir, dir, nil, "", args)
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		projects := t.TempDir()
		if err := os.MkdirAll(filepath.Join(projects, "p"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projects, "p", "claude-1.jsonl"), []byte(`{"type":"user"}`+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		m.usage = usage.NewReader(projects)
		if err := RecordSessionStart(m.store, sess.ID, "claude-1", SourceStartup); err != nil {
			t.Fatalf("RecordSessionStart: %v", err)
		}
		m.Reload()
		return sess
	}
	// setElsewhere writes the session's args as `claude-deck args` does, from another process.
	setElsewhere := func(t *testing.T, m *Manager, id DeckSessionID, args []string) {
		t.Helper()
		if _, err := SetClaudeArgs(otherProcess(t, m), string(id), args); err != nil {
			t.Fatalf("SetClaudeArgs: %v", err)
		}
		m.Reload()
	}
	tests := []struct {
		name  string
		start func(t *testing.T, m *Manager) DeckSessionID
		want  []string // the session's args in the launch, in order
		gone  []string // args the launch must not have
	}{
		{
			name: "create passes and stores them",
			start: func(t *testing.T, m *Manager) DeckSessionID {
				dir := t.TempDir()
				sess, err := m.CreateSession(context.Background(), dir, dir, nil, "hi", []string{"--mcp-config", "/c.json"})
				if err != nil {
					t.Fatalf("CreateSession: %v", err)
				}
				return sess.ID
			},
			want: []string{"--mcp-config", "/c.json"},
		},
		{
			name: "fork takes its own, not its source's",
			start: func(t *testing.T, m *Manager) DeckSessionID {
				useFakeJJ(t, m, false)
				src := started(t, m, []string{"--src"})
				fork, err := m.ForkSession(context.Background(), src.ID, "hi", []string{"--own"})
				if err != nil {
					t.Fatalf("ForkSession: %v", err)
				}
				return fork.ID
			},
			want: []string{"--own"},
			gone: []string{"--src"},
		},
		{
			name: "fork without args has none of its source's",
			start: func(t *testing.T, m *Manager) DeckSessionID {
				useFakeJJ(t, m, false)
				src := started(t, m, []string{"--src"})
				fork, err := m.ForkSession(context.Background(), src.ID, "hi", nil)
				if err != nil {
					t.Fatalf("ForkSession: %v", err)
				}
				return fork.ID
			},
			gone: []string{"--src"},
		},
		{
			name: "resume takes the args set after the start",
			start: func(t *testing.T, m *Manager) DeckSessionID {
				sess := started(t, m, []string{"--a"})
				setElsewhere(t, m, sess.ID, []string{"--b"})
				if _, err := m.Kill(sess.ID); err != nil {
					t.Fatalf("Kill: %v", err)
				}
				if err := m.ResumeSession(context.Background(), sess.ID); err != nil {
					t.Fatalf("ResumeSession: %v", err)
				}
				return sess.ID
			},
			want: []string{"--b"},
			gone: []string{"--a"},
		},
		{
			name: "restart takes the args set after the start",
			start: func(t *testing.T, m *Manager) DeckSessionID {
				sess := started(t, m, []string{"--a"})
				setElsewhere(t, m, sess.ID, []string{"--b"})
				if err := m.Restart(context.Background(), sess.ID); err != nil {
					t.Fatalf("Restart: %v", err)
				}
				return sess.ID
			},
			want: []string{"--b"},
			gone: []string{"--a"},
		},
		{
			name: "restart after the args were removed passes none",
			start: func(t *testing.T, m *Manager) DeckSessionID {
				sess := started(t, m, []string{"--a"})
				setElsewhere(t, m, sess.ID, nil)
				if err := m.Restart(context.Background(), sess.ID); err != nil {
					t.Fatalf("Restart: %v", err)
				}
				return sess.ID
			},
			gone: []string{"--a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, be := newTestManager(t)
			m.config.ProjectArgsFunc = func(string) []string { return []string{"--project"} }
			id := tt.start(t, m)

			args := be.started[len(be.started)-1].Args
			end := len(args)
			if i := slices.Index(args, "--"); i >= 0 {
				end = i // the prompt follows
			}
			p := slices.Index(args, "--project")
			if p < 0 {
				t.Fatalf("args %q lack the project's", args)
			}
			if got := args[p+1 : end]; !slices.Equal(got, tt.want) {
				t.Errorf("args after the project's = %q, want %q (all: %q)", got, tt.want, args)
			}
			for _, g := range tt.gone {
				if slices.Contains(args, g) {
					t.Errorf("args %q have %q", args, g)
				}
			}
			if got := mustGet(t, m.store, id).ClaudeArgs; !slices.Equal(got, tt.want) {
				t.Errorf("stored args = %q, want %q", got, tt.want)
			}
		})
	}
}

// Every launch tags the session's telemetry with its own deck ID, name and
// repository, after what claude-deck itself inherited, and sets the variable once.
func TestStartSession_PassesResourceAttributes(t *testing.T) {
	launches := []struct {
		name  string
		start func(t *testing.T, m *Manager) (*Session, error)
	}{
		{"create", func(t *testing.T, m *Manager) (*Session, error) {
			dir := t.TempDir()
			return m.CreateSession(context.Background(), dir, dir, nil, "", nil)
		}},
		{"fork", func(t *testing.T, m *Manager) (*Session, error) {
			useFakeJJ(t, m, false)
			src := createPlainSession(t, m)
			if err := RecordSessionStart(m.store, src.ID, "ctx-1", SourceStartup); err != nil {
				t.Fatalf("RecordSessionStart: %v", err)
			}
			m.Reload()
			return m.ForkSession(context.Background(), src.ID, "", nil)
		}},
		{"resume", func(t *testing.T, m *Manager) (*Session, error) {
			sess := createPlainSession(t, m)
			if err := RecordSessionStart(m.store, sess.ID, "claude-1", SourceStartup); err != nil {
				t.Fatalf("RecordSessionStart: %v", err)
			}
			if _, err := m.Kill(sess.ID); err != nil {
				t.Fatalf("Kill: %v", err)
			}
			return sess, m.ResumeSession(context.Background(), sess.ID)
		}},
	}
	for _, launch := range launches {
		t.Run(launch.name, func(t *testing.T) {
			m, be := newTestManager(t)
			m.config.Getenv = func(k string) string {
				if k == envOTelResourceAttributes {
					return "service.name=x"
				}
				return ""
			}
			sess, err := launch.start(t, m)
			if err != nil {
				t.Fatalf("start: %v", err)
			}
			r := mustGet(t, m.store, sess.ID)
			if r.Name == "" {
				t.Fatal("the session has no name to pass")
			}
			want := envOTelResourceAttributes + "=service.name=x,deck.session_id=" + string(sess.ID) +
				",deck.name=" + percentEncode(r.Name) + ",deck.repo=" + percentEncode(filepath.Base(r.RepoPath))
			var got []string
			for _, e := range be.started[len(be.started)-1].Env {
				if strings.HasPrefix(e, envOTelResourceAttributes+"=") {
					got = append(got, e)
				}
			}
			if len(got) != 1 || got[0] != want {
				t.Errorf("OTEL entries = %q, want [%q]", got, want)
			}
		})
	}
}

func TestCreateSession_WritesStoreBeforeReturning(t *testing.T) {
	m, be := newTestManager(t)
	m.config.DeckCommand = "/opt/claude-deck"
	m.config.PluginDir = "/data/plugin"

	sess := createPlainSession(t, m)

	r := mustGet(t, m.store, sess.ID)
	if r.Status != StatusStarting.ID() || r.LaunchedAt == nil || r.LaunchingAt != nil {
		t.Errorf("Status = %q launched_at = %v launching_at = %v, want starting with a launch time and no launch in progress", r.Status, r.LaunchedAt, r.LaunchingAt)
	}
	if got := sess.Snapshot().Status; got != StatusStarting {
		t.Errorf("in-memory status = %v, want starting", got)
	}
	if r.PID != be.windows[sess.ID] || r.PID == 0 {
		t.Errorf("PID = %d, want the window PID %d", r.PID, be.windows[sess.ID])
	}
	if !sess.IsProcessAlive() {
		t.Error("in-memory session has no process after create")
	}

	opts := be.started[0]
	wantExit := []string{"/opt/claude-deck", "hook", "exited", "--session", string(sess.ID)}
	if !slices.Equal(opts.OnExit, wantExit) {
		t.Errorf("OnExit = %v, want %v", opts.OnExit, wantExit)
	}
	for _, want := range []string{
		EnvSessionID + "=" + string(sess.ID),
		EnvDataDir + "=" + m.config.DataDir,
		EnvCommand + "=/opt/claude-deck",
	} {
		if !slices.Contains(opts.Env, want) {
			t.Errorf("Env %v lacks %q", opts.Env, want)
		}
	}
	if !slices.Contains(opts.Args, "--plugin-dir") {
		t.Errorf("Args %v lack --plugin-dir", opts.Args)
	}
}

func TestCreateSession_MissingWorkDir(t *testing.T) {
	m, be := newTestManager(t)
	repo := t.TempDir()
	missing := filepath.Join(repo, "not-there")

	if _, err := m.CreateSession(context.Background(), repo, missing, nil, "", nil); err == nil {
		t.Fatal("CreateSession in a missing directory succeeded")
	}
	if len(be.started) != 0 {
		t.Errorf("a process was started: %+v", be.started)
	}
	if recs, _ := m.store.List(); len(recs) != 0 {
		t.Errorf("store has rows after the refused create: %+v", recs)
	}
}

func TestProcessOpts_WithoutDeckCommand(t *testing.T) {
	m, _ := newTestManager(t)
	opts := m.processOpts("abc", "", "", "/w", agentruntime.StartSpec{Command: "claude"})
	if opts.OnExit != nil {
		t.Errorf("OnExit = %v, want nil when DeckCommand is empty", opts.OnExit)
	}
	for _, e := range opts.Env {
		if strings.HasPrefix(e, EnvCommand+"=") {
			t.Errorf("Env has %q although DeckCommand is empty", e)
		}
	}
}

// The session is still starting (no hook came): its launch is over, so it closes.
func TestKill(t *testing.T) {
	m, be := newTestManager(t)
	sess := createPlainSession(t, m)
	if got := mustGet(t, m.store, sess.ID).Status; got != StatusStarting.ID() {
		t.Fatalf("status before Kill = %q, want starting", got)
	}

	if _, err := m.Kill(sess.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	r := mustGet(t, m.store, sess.ID)
	if r.Status != StatusCompleted.ID() || r.FinishedAt == nil || r.ClosingAt != nil {
		t.Errorf("after Kill: status=%q finished=%v closing=%v", r.Status, r.FinishedAt, r.ClosingAt)
	}
	if be.IsActive(sess.ID) {
		t.Error("window still alive after Kill")
	}
	if got := m.GetSession(sess.ID).ShownStatus(); got != StatusCompleted {
		t.Errorf("in-memory status = %v, want Completed", got)
	}
}

// A session closed earlier has no workspace left; closing it again must not
// drop the revisions the first close saved for resume.
func TestKill_AlreadyClosedKeepsSavedRevisions(t *testing.T) {
	m, _ := newTestManager(t)
	finished := time.Now().Add(-time.Hour)
	if err := m.store.Insert(store.Record{
		ID: "closed", Name: "abcd1234", RepoPath: t.TempDir(),
		Status: StatusCompleted.ID(), FinishedAt: &finished,
		LastJJRevision: "at-rev", LastJJParentRevision: "parent-rev",
	}); err != nil {
		t.Fatalf("Insert: %v", err)
	}

	if _, err := m.Kill("closed"); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	r := mustGet(t, m.store, "closed")
	if r.LastJJRevision != "at-rev" || r.LastJJParentRevision != "parent-rev" {
		t.Errorf("revisions = %q %q, want at-rev parent-rev", r.LastJJRevision, r.LastJJParentRevision)
	}
	if r.Status != StatusCompleted.ID() || !r.FinishedAt.Equal(finished) || r.ClosingAt != nil {
		t.Errorf("after second Kill: status=%q finished=%v closing=%v", r.Status, r.FinishedAt, r.ClosingAt)
	}
}

func TestKill_RefusedWhileAnotherProcessCloses(t *testing.T) {
	m, be := newTestManager(t)
	sess := createPlainSession(t, m)

	other := otherProcess(t, m)
	if _, err := other.Update(string(sess.ID), func(r *store.Record) error {
		return beginClose(r, time.Now())
	}); err != nil {
		t.Fatalf("beginClose from other process: %v", err)
	}

	if _, err := m.Kill(sess.ID); !errors.Is(err, ErrClosing) {
		t.Fatalf("Kill error = %v, want ErrClosing", err)
	}
	if !be.IsActive(sess.ID) {
		t.Error("refused Kill still stopped the window")
	}
}

// Close snapshots the working copy before it removes the workspace, and keeps
// the workspace when the snapshot fails: changes jj has not taken in would be
// lost for good with the directory.
func TestKill_Workspace(t *testing.T) {
	const (
		snapshot       = "log --no-graph --color=never -r @ -T change_id"
		snapshotParent = "log --no-graph --color=never -r @- -T change_id"
		forget         = "--ignore-working-copy workspace forget ws"
	)
	tests := []struct {
		name          string
		workspaceName string
		dirExists     bool
		logFails      bool
		wantJJ        []string
		wantDir       bool
		wantKept      bool
		wantWSName    string
		wantRevs      [2]string
	}{
		{
			name: "snapshot succeeds: removed, revisions saved", workspaceName: "ws", dirExists: true,
			wantJJ: []string{snapshot, snapshotParent, forget}, wantRevs: [2]string{"rev@", "rev@-"},
		},
		{
			name: "snapshot fails: kept with the row pointing at it", workspaceName: "ws", dirExists: true, logFails: true,
			wantJJ: []string{snapshot}, wantDir: true, wantKept: true, wantWSName: "ws", wantRevs: [2]string{"at-old", "parent-old"},
		},
		{
			name: "directory already gone: forgotten without a snapshot", workspaceName: "ws",
			wantJJ: []string{forget},
		},
		{
			name: "no workspace: jj is not run", workspaceName: "", dirExists: true,
			wantDir: true, wantRevs: [2]string{"at-old", "parent-old"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, be := newTestManager(t)
			jjCalls := useFakeJJ(t, m, tt.logFails)
			sess := createPlainSession(t, m)

			r := mustGet(t, m.store, sess.ID)
			wsRoot := m.ws().root(r.RepoPath, "ws")
			if tt.workspaceName == "" {
				wsRoot = r.RepoPath
			}
			if tt.dirExists {
				if err := os.MkdirAll(wsRoot, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := m.store.Update(string(sess.ID), func(r *store.Record) error {
				r.Name = "ws" // a workspace is named after its session
				r.Isolation = store.IsolationDirect
				if tt.workspaceName != "" {
					r.Isolation = store.IsolationWorkspace
				}
				r.WorkspaceName = tt.workspaceName
				r.WorkspacePath = wsRoot
				r.LastJJRevision, r.LastJJParentRevision = "at-old", "parent-old"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			m.Reload()
			before := len(jjCalls()) // CreateSession reads the bookmark

			res, err := m.Kill(sess.ID)
			if err != nil {
				t.Fatalf("Kill: %v", err)
			}

			if got := jjCalls()[before:]; !slices.Equal(got, tt.wantJJ) {
				t.Errorf("jj calls = %q, want %q", got, tt.wantJJ)
			}
			_, statErr := os.Stat(wsRoot)
			if gotDir := statErr == nil; gotDir != tt.wantDir {
				t.Errorf("directory exists = %v, want %v", gotDir, tt.wantDir)
			}
			wantKept := ""
			if tt.wantKept {
				wantKept = wsRoot
			}
			if res.WorkspaceKept != wantKept {
				t.Errorf("WorkspaceKept = %q, want %q", res.WorkspaceKept, wantKept)
			}
			got := mustGet(t, m.store, sess.ID)
			if got.WorkspaceName != tt.wantWSName {
				t.Errorf("row WorkspaceName = %q, want %q", got.WorkspaceName, tt.wantWSName)
			}
			if gotRevs := [2]string{got.LastJJRevision, got.LastJJParentRevision}; gotRevs != tt.wantRevs {
				t.Errorf("row revisions = %q, want %q", gotRevs, tt.wantRevs)
			}
			if got.Status != StatusCompleted.ID() || got.FinishedAt == nil || got.ClosingAt != nil {
				t.Errorf("after Kill: status=%q finished=%v closing=%v", got.Status, got.FinishedAt, got.ClosingAt)
			}
			if be.IsActive(sess.ID) {
				t.Error("window still alive after Kill")
			}
		})
	}
}

// A workspace kept by close is reused as it is by resume, not recreated.
func TestResumeSession_ReusesWorkspaceKeptByClose(t *testing.T) {
	m, be := newTestManager(t)
	jjCalls := useFakeJJ(t, m, true)
	sess := createPlainSession(t, m)
	if err := RecordSessionStart(m.store, sess.ID, "claude-1", SourceStartup); err != nil {
		t.Fatalf("RecordSessionStart: %v", err)
	}
	r := mustGet(t, m.store, sess.ID)
	wsRoot := m.ws().root(r.RepoPath, "ws")
	if err := os.MkdirAll(wsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.Update(string(sess.ID), func(r *store.Record) error {
		r.Name = "ws" // a workspace is named after its session
		r.Isolation = store.IsolationWorkspace
		r.WorkspaceName = "ws"
		r.WorkspacePath = wsRoot
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m.Reload()

	res, err := m.Kill(sess.ID)
	if err != nil || res.WorkspaceKept != wsRoot {
		t.Fatalf("Kill = %+v, %v; want the workspace kept", res, err)
	}
	if err := m.ResumeSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}

	if got := be.started[len(be.started)-1].WorkDir; got != wsRoot {
		t.Errorf("resumed in %q, want the kept workspace %q", got, wsRoot)
	}
	for _, c := range jjCalls() {
		if strings.HasPrefix(c, "workspace add") {
			t.Errorf("resume recreated the workspace: %q", c)
		}
	}
}

// Restart stops the process and resumes the newest conversation in the same
// workspace, which it neither removes nor makes again. It refuses as close
// does, and leaves the session finished with its workspace when resume fails.
func TestRestart(t *testing.T) {
	tests := []struct {
		name string
		// othersClosing is another process having begun to close the session.
		othersClosing bool
		// noTranscript leaves the conversations without a message to resume.
		noTranscript bool
		startErr     error
		wantErr      error
		wantStatus   Status
		wantAlive    bool
	}{
		{name: "resumes the newest conversation in the kept workspace", wantStatus: StatusStarting, wantAlive: true},
		{name: "refused while another process closes", othersClosing: true, wantErr: ErrClosing, wantStatus: StatusIdle, wantAlive: true},
		{name: "refused before stopping when no conversation has a message", noTranscript: true, wantErr: ErrNoConversation, wantStatus: StatusIdle, wantAlive: true},
		{name: "a failed resume leaves it finished", startErr: errors.New("tmux is gone"), wantErr: errAny, wantStatus: StatusCompleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, be := newTestManager(t)
			jjCalls := useFakeJJ(t, m, false)
			// claude-2 holds a message: a /clear with none is dropped when the process ends (applyExited).
			projects := t.TempDir()
			if err := os.MkdirAll(filepath.Join(projects, "p"), 0o755); err != nil {
				t.Fatal(err)
			}
			if !tt.noTranscript {
				if err := os.WriteFile(filepath.Join(projects, "p", "claude-2.jsonl"), []byte(`{"type":"user"}`+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			m.usage = usage.NewReader(projects)
			sess := createPlainSession(t, m)
			for _, step := range []struct{ id, source string }{{"claude-1", SourceStartup}, {"claude-2", SourceClear}} {
				if err := RecordSessionStart(m.store, sess.ID, ClaudeSessionID(step.id), step.source); err != nil {
					t.Fatalf("RecordSessionStart: %v", err)
				}
			}
			r := mustGet(t, m.store, sess.ID)
			wsRoot := m.ws().root(r.RepoPath, "ws")
			if err := os.MkdirAll(wsRoot, 0o755); err != nil {
				t.Fatal(err)
			}
			if _, err := m.store.Update(string(sess.ID), func(r *store.Record) error {
				r.Name = "ws"
				r.Isolation = store.IsolationWorkspace
				r.WorkspaceName = "ws"
				r.WorkspacePath = wsRoot
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if tt.othersClosing {
				if _, err := otherProcess(t, m).Update(string(sess.ID), func(r *store.Record) error {
					return beginClose(r, time.Now())
				}); err != nil {
					t.Fatal(err)
				}
			}
			m.Reload()
			startsBefore := len(be.started)
			be.startErr = tt.startErr

			err := m.Restart(context.Background(), sess.ID)

			switch {
			case tt.wantErr == nil && err != nil:
				t.Fatalf("Restart: %v", err)
			case tt.wantErr == errAny && err == nil, tt.wantErr != nil && tt.wantErr != errAny && !errors.Is(err, tt.wantErr):
				t.Fatalf("Restart error = %v, want %v", err, tt.wantErr)
			}
			got := mustGet(t, m.store, sess.ID)
			if got.Status != tt.wantStatus.ID() {
				t.Errorf("status = %q, want %q", got.Status, tt.wantStatus.ID())
			}
			if be.IsActive(sess.ID) != tt.wantAlive {
				t.Errorf("window alive = %v, want %v", be.IsActive(sess.ID), tt.wantAlive)
			}
			if got.WorkspaceName != "ws" || got.WorkspacePath != wsRoot {
				t.Errorf("workspace = %q %q, want it kept at %q", got.WorkspaceName, got.WorkspacePath, wsRoot)
			}
			if _, err := os.Stat(wsRoot); err != nil {
				t.Errorf("workspace directory: %v", err)
			}
			for _, c := range jjCalls() {
				if strings.HasPrefix(c, "workspace forget") || strings.HasPrefix(c, "workspace add") {
					t.Errorf("restart touched the workspace: %q", c)
				}
			}
			if tt.wantErr != nil {
				return
			}
			if len(be.started) != startsBefore+1 {
				t.Fatalf("started %d processes, want 1", len(be.started)-startsBefore)
			}
			opts := be.started[len(be.started)-1]
			args := strings.Join(opts.Args, " ")
			if !strings.Contains(args, "claude-2") || strings.Contains(args, "claude-1") {
				t.Errorf("resumed with %q, want the newest conversation claude-2", args)
			}
			if opts.WorkDir != wsRoot {
				t.Errorf("resumed in %q, want %q", opts.WorkDir, wsRoot)
			}
			if got.PID != be.windows[sess.ID] {
				t.Errorf("pid = %d, want the new window's %d", got.PID, be.windows[sess.ID])
			}
		})
	}
}

// A new workspace starts on the base revision given, or on trunk() without one.
func TestCreateSession_BaseRev(t *testing.T) {
	tests := []struct {
		name    string
		ws      NewWorkspace
		wantNew string
	}{
		{name: "trunk() by default", ws: NewWorkspace{}, wantNew: "new trunk()"},
		{name: "the base revision given", ws: NewWorkspace{BaseRev: "c0ffee"}, wantNew: "new c0ffee"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newTestManager(t)
			jjCalls := useFakeJJ(t, m, false)
			repo := t.TempDir()
			if _, err := m.CreateSession(context.Background(), repo, repo, &tt.ws, "", nil); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			var news []string
			for _, c := range jjCalls() {
				if strings.HasPrefix(c, "new ") {
					news = append(news, c)
				}
			}
			if len(news) != 1 || news[0] != tt.wantNew {
				t.Errorf("jj new calls = %q, want %q", news, tt.wantNew)
			}
		})
	}
}

// errAny is a wanted error that may be any error.
var errAny = errors.New("any error")

// Resume makes a removed workspace again from its saved revisions, in the same
// subproject; a direct session starts in its directory without jj.
func TestResumeSession_Isolation(t *testing.T) {
	tests := []struct {
		name        string
		isolation   string
		emptyPath   bool
		wantJJAdd   bool
		wantWorkDir func(m *Manager, repo string) string
	}{
		{
			name: "removed workspace is made again", isolation: store.IsolationWorkspace, wantJJAdd: true,
			wantWorkDir: func(m *Manager, repo string) string {
				return filepath.Join(m.ws().root(repo, "ws"), "packages", "api")
			},
		},
		{
			name: "direct session is not given a workspace", isolation: store.IsolationDirect,
			wantWorkDir: func(_ *Manager, repo string) string { return repo },
		},
		{
			// An empty path does not make it a removed workspace: the kind is recorded.
			name: "direct session without a recorded directory starts in the repository", isolation: store.IsolationDirect,
			emptyPath:   true,
			wantWorkDir: func(_ *Manager, repo string) string { return repo },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, be := newTestManager(t)
			jjCalls := useFakeJJ(t, m, false)
			sess := createPlainSession(t, m)
			if err := RecordSessionStart(m.store, sess.ID, "claude-1", SourceStartup); err != nil {
				t.Fatal(err)
			}
			if _, err := m.Kill(sess.ID); err != nil {
				t.Fatal(err)
			}
			repo := mustGet(t, m.store, sess.ID).RepoPath
			if _, err := m.store.Update(string(sess.ID), func(r *store.Record) error {
				r.Name = "ws"
				r.Isolation = tt.isolation
				r.SubProjectDir = filepath.Join("packages", "api")
				r.WorkspaceName = ""
				r.WorkspacePath = ""
				if tt.isolation == store.IsolationDirect && !tt.emptyPath {
					r.WorkspacePath = repo
				}
				r.LastJJRevision, r.LastJJParentRevision = "at-rev", "parent-rev"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			m.Reload()
			// The fake jj makes only the workspace root; a real checkout has the subproject in it.
			if err := os.MkdirAll(tt.wantWorkDir(m, repo), 0o755); err != nil {
				t.Fatal(err)
			}
			before := len(jjCalls())

			if err := m.ResumeSession(context.Background(), sess.ID); err != nil {
				t.Fatalf("ResumeSession: %v", err)
			}

			added := false
			for _, c := range jjCalls()[before:] {
				added = added || strings.HasPrefix(c, "workspace add")
			}
			if added != tt.wantJJAdd {
				t.Errorf("workspace add called = %v, want %v (calls %q)", added, tt.wantJJAdd, jjCalls()[before:])
			}
			want := tt.wantWorkDir(m, repo)
			if got := be.started[len(be.started)-1].WorkDir; got != want {
				t.Errorf("started in %q, want %q", got, want)
			}
			iso := isolationFromRecord(mustGet(t, m.store, sess.ID))
			if iso.IsWorkspace() != tt.wantJJAdd || (tt.wantJJAdd && (!iso.HasWorkspace() || iso.WorkDir() != want)) {
				t.Errorf("stored isolation = %+v", iso)
			}
		})
	}
}

func TestResumeSession(t *testing.T) {
	m, be := newTestManager(t)
	sess := createPlainSession(t, m)
	if err := RecordSessionStart(m.store, sess.ID, "claude-1", SourceStartup); err != nil {
		t.Fatalf("RecordSessionStart: %v", err)
	}
	if _, err := m.Kill(sess.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}

	if err := m.ResumeSession(context.Background(), sess.ID); err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	r := mustGet(t, m.store, sess.ID)
	if r.Status != StatusStarting.ID() || r.FinishedAt != nil || r.PID != be.windows[sess.ID] || r.LaunchedAt == nil || r.LaunchingAt != nil {
		t.Errorf("after resume: status=%q finished=%v pid=%d window pid=%d launched=%v launching=%v",
			r.Status, r.FinishedAt, r.PID, be.windows[sess.ID], r.LaunchedAt, r.LaunchingAt)
	}
	if args := be.started[len(be.started)-1].Args; !slices.Contains(args, "claude-1") {
		t.Errorf("resume args %v lack the Claude session ID", args)
	}

	// The row is no longer finished, so a second resume (e.g. from another process) fails.
	delete(be.windows, sess.ID)
	if err := m.ResumeSession(context.Background(), sess.ID); err == nil {
		t.Error("second resume of a running session succeeded")
	}
}

func TestResumeSession_WithoutClaudeIDRestoresCompleted(t *testing.T) {
	m, _ := newTestManager(t)
	sess := createPlainSession(t, m)
	if _, err := m.Kill(sess.ID); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := m.ResumeSession(context.Background(), sess.ID); err == nil {
		t.Fatal("ResumeSession without a Claude session ID succeeded")
	}
	if r := mustGet(t, m.store, sess.ID); r.Status != StatusCompleted.ID() {
		t.Errorf("Status = %q after failed resume, want completed", r.Status)
	}
}

func TestResumeSession_FailsWhenWorkspaceCannotBeRecreated(t *testing.T) {
	m, be := newTestManager(t)
	m.config.JJ = &jj.Runner{Command: "false"} // every jj command fails
	finished := time.Now()
	// A session whose workspace a close has removed.
	rec := store.Record{
		ID: "s1", Name: "shoko-0001", RepoPath: t.TempDir(),
		Status: StatusCompleted.ID(), FinishedAt: &finished,
		SessionChain: []string{"claude-1"},
	}
	if err := m.store.Tx(func(tx *store.Tx) error { return tx.Put(rec) }); err != nil {
		t.Fatalf("Put: %v", err)
	}

	if err := m.ResumeSession(context.Background(), "s1"); err == nil {
		t.Fatal("ResumeSession succeeded without a workspace")
	}
	if len(be.started) != 0 {
		t.Errorf("started a process in %q", be.started[0].WorkDir)
	}
	r := mustGet(t, m.store, "s1")
	if r.Status != StatusError.ID() || r.ErrorMessage == "" || r.WorkspacePath != "" {
		t.Errorf("after failed resume: status=%q error=%q workspace=%q", r.Status, r.ErrorMessage, r.WorkspacePath)
	}
}

func TestResumeSession_AdoptsExternalSession(t *testing.T) {
	m, be := newTestManager(t)
	dir := t.TempDir()
	ext := &Session{
		ID: "ext", Name: "abcd1234", RepoPath: dir, Isolation: DirectIsolation(dir),
		Origin: OriginExternal, SessionChain: []ClaudeSessionID{"claude-ext"},
	}
	m.mu.Lock()
	m.sessions[ext.ID] = ext
	m.mu.Unlock()

	if err := m.ResumeSession(context.Background(), "ext"); err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	r := mustGet(t, m.store, "ext")
	if r.Status != StatusStarting.ID() || r.PID != be.windows["ext"] {
		t.Errorf("adopted session: status=%q pid=%d", r.Status, r.PID)
	}
	if got := m.GetSession("ext").Snapshot(); got.Status != StatusStarting || got.Origin != OriginDeck {
		t.Errorf("in-memory status, origin = %v, %v; want Starting, Deck", got.Status, got.Origin)
	}
}

// A row with a status this version does not know (a newer claude-deck wrote
// it) is shown as Unknown, has no process, and keeps its status when this
// version writes the row for other reasons.
func TestUnknownStatusRow(t *testing.T) {
	m, _ := newTestManager(t)
	if err := m.store.Insert(store.Record{ID: "new", Name: "newer", RepoPath: t.TempDir(), Status: "bogus"}); err != nil {
		t.Fatal(err)
	}
	m.Reload()

	snap := m.GetSession("new").Snapshot()
	if snap.Status != StatusUnknown || snap.Origin != OriginDeck || snap.HasProcess() {
		t.Errorf("snapshot: status=%v origin=%v process=%v", snap.Status, snap.Origin, snap.HasProcess())
	}
	m.PersistAll()
	if err := m.SetPinned("new", true); err != nil {
		t.Fatal(err)
	}
	if got := mustGet(t, m.store, "new").Status; got != "bogus" {
		t.Errorf("stored status = %q, want bogus kept", got)
	}
}

func TestReload_FollowsOtherProcesses(t *testing.T) {
	m, _ := newTestManager(t)
	sess := createPlainSession(t, m)
	other := otherProcess(t, m)

	// A discovered external session for the Claude session the deck session is about to report.
	ext := &Session{ID: "ext", Origin: OriginExternal, SessionChain: []ClaudeSessionID{"claude-1"}}
	m.mu.Lock()
	m.sessions[ext.ID] = ext
	m.mu.Unlock()

	if err := RecordSessionStart(other, sess.ID, "claude-1", SourceStartup); err != nil {
		t.Fatalf("RecordSessionStart: %v", err)
	}
	if err := RecordHookStatus(other, sess.ID, ActivityWaitingApproval, Wait{}); err != nil {
		t.Fatalf("RecordHookStatus: %v", err)
	}
	m.Reload()

	snap := m.GetSession(sess.ID).Snapshot()
	if snap.Status != StatusWaitingApproval || snap.RuntimeSessionID != "claude-1" {
		t.Errorf("after reload: status=%v claude=%q", snap.Status, snap.RuntimeSessionID)
	}
	if m.GetSession("ext") != nil {
		t.Error("external session for a Claude ID now owned by a deck session was kept")
	}

	// A wait for the user's action reaches the list with its reason, and the next activity clears it.
	const reason = "gcloud auth login を実行してください"
	if err := RecordHookStatus(other, sess.ID, ActivityWaitingAction, Wait{Kind: WaitCommand, Reason: reason}); err != nil {
		t.Fatalf("RecordHookStatus: %v", err)
	}
	m.Reload()
	if snap := m.GetSession(sess.ID).Snapshot(); snap.Status != StatusWaitingAction || snap.StatusReason != reason {
		t.Errorf("after the wait: status=%v reason=%q, want waiting_action and %q", snap.Status, snap.StatusReason, reason)
	}
	if err := RecordHookStatus(other, sess.ID, ActivityRunning, Wait{}); err != nil {
		t.Fatalf("RecordHookStatus: %v", err)
	}
	m.Reload()
	if snap := m.GetSession(sess.ID).Snapshot(); snap.Status != StatusRunning || snap.StatusReason != "" {
		t.Errorf("after the next turn: status=%v reason=%q, want running and no reason", snap.Status, snap.StatusReason)
	}

	if err := other.Delete(string(sess.ID)); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	m.Reload()
	if m.GetSession(sess.ID) != nil {
		t.Error("session deleted by another process is still in memory")
	}
}

func TestReload_KeepsProjectedFields(t *testing.T) {
	m, _ := newTestManager(t)
	sess := createPlainSession(t, m)
	sess.ApplyFileActivity(time.Unix(1_800_000_000, 0))

	if err := RecordHookStatus(otherProcess(t, m), sess.ID, ActivityRunning, Wait{}); err != nil {
		t.Fatalf("RecordHookStatus: %v", err)
	}
	m.Reload()

	snap := sess.Snapshot()
	if !snap.LastActivity.Equal(time.Unix(1_800_000_000, 0)) {
		t.Errorf("LastActivity = %v, overwritten by the store", snap.LastActivity)
	}
	if snap.Status != StatusRunning {
		t.Errorf("Status = %v, want Running", snap.Status)
	}
}

func TestReconcileTmux(t *testing.T) {
	m, be := newTestManager(t)
	finished := time.Now().Add(-time.Hour)
	launching := time.Now()
	staleLaunch := time.Now().Add(-launchTimeout - time.Second)
	for _, r := range []store.Record{
		{ID: "stale-finished", Status: StatusCompleted.ID(), FinishedAt: &finished},
		{ID: "gone-running", Status: StatusRunning.ID(), PID: 7},
		// A CLI in another process may be launching while the TUI starts.
		{ID: "launching", Status: StatusIdle.ID(), LaunchingAt: &launching},
		{ID: "launch-crashed", Status: StatusIdle.ID(), LaunchingAt: &staleLaunch},
		{ID: "alive-idle", Status: StatusIdle.ID(), PID: 8},
	} {
		if err := m.store.Insert(r); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	be.windows["stale-finished"] = 11
	be.windows["alive-idle"] = 8
	be.windows["orphan"] = 12

	m.ReconcileTmux()

	tests := []struct {
		id         DeckSessionID
		wantStatus Status
	}{
		{"stale-finished", StatusIdle},
		{"gone-running", StatusCompleted},
		{"launching", StatusIdle},
		{"launch-crashed", StatusCompleted},
		{"alive-idle", StatusIdle},
	}
	for _, tt := range tests {
		t.Run(string(tt.id), func(t *testing.T) {
			if got := m.GetSession(tt.id).ShownStatus(); got != tt.wantStatus {
				t.Errorf("status = %v, want %v", got, tt.wantStatus)
			}
		})
	}
	if r := mustGet(t, m.store, "stale-finished"); r.PID != 11 || r.FinishedAt != nil {
		t.Errorf("stale-finished: pid=%d finished=%v", r.PID, r.FinishedAt)
	}
	if be.IsActive("orphan") {
		t.Error("orphan window was not killed")
	}
}

func TestMarkVanishedSessions(t *testing.T) {
	m, be := newTestManager(t)
	now := time.Now()
	stale := now.Add(-3 * time.Minute)
	for _, r := range []store.Record{
		{ID: "gone", Status: StatusRunning.ID(), PID: 7},
		{ID: "gone-without-pid", Status: StatusIdle.ID()},
		{ID: "launching", Status: StatusIdle.ID(), LaunchingAt: &now},
		{ID: "launch-crashed", Status: StatusIdle.ID(), LaunchingAt: &stale},
		{ID: "closing", Status: StatusIdle.ID(), PID: 9, ClosingAt: &now},
		{ID: "close-crashed", Status: StatusIdle.ID(), PID: 9, ClosingAt: &stale},
		{ID: "alive", Status: StatusIdle.ID(), PID: 10},
	} {
		if err := m.store.Insert(r); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	be.windows["alive"] = 10

	m.markVanishedSessions()

	tests := []struct {
		id   DeckSessionID
		want string
	}{
		{"gone", StatusCompleted.ID()},
		{"gone-without-pid", StatusCompleted.ID()},
		{"launching", StatusIdle.ID()},
		{"launch-crashed", StatusCompleted.ID()},
		{"closing", StatusIdle.ID()},
		{"close-crashed", StatusCompleted.ID()},
		{"alive", StatusIdle.ID()},
	}
	for _, tt := range tests {
		t.Run(string(tt.id), func(t *testing.T) {
			if got := mustGet(t, m.store, tt.id).Status; got != tt.want {
				t.Errorf("status = %q, want %q", got, tt.want)
			}
		})
	}
}

// The window list is taken before the transaction. A launch that claims the row
// in between must not be marked exited.
func TestMarkVanished_RereadsTheRow(t *testing.T) {
	m, _ := newTestManager(t)
	if err := m.store.Insert(store.Record{ID: "s", Status: StatusCompleted.ID()}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	// Another process resumes the session after this process decided the window is gone.
	if _, err := otherProcess(t, m).Update("s", func(r *store.Record) error {
		return beginResume(r, time.Now(), true)
	}); err != nil {
		t.Fatalf("beginResume: %v", err)
	}
	if err := markVanished(m.store, m.usage, "s"); err != nil {
		t.Fatalf("markVanished: %v", err)
	}
	if got := mustGet(t, m.store, "s").Status; got != StatusStarting.ID() {
		t.Errorf("status = %q, want starting (launch in progress)", got)
	}
}

func TestPruneOldSessions(t *testing.T) {
	m, _ := newTestManager(t)
	m.config.MaxSessions = 1
	at := func(sec int64) time.Time { return time.Unix(1_700_000_000+sec, 0) }
	now := time.Now()
	for _, r := range []store.Record{
		{ID: "newest", Status: StatusCompleted.ID(), LastActivity: at(9)},
		// The TUI last persisted LastActivity long ago, but the session was closed after "newest".
		{ID: "closed-later", Status: StatusCompleted.ID(), LastActivity: at(0), FinishedAt: new(at(10))},
		{ID: "old-finished", Status: StatusCompleted.ID(), LastActivity: at(1)},
		{ID: "old-closing", Status: StatusCompleted.ID(), LastActivity: at(1), ClosingAt: &now},
		{ID: "old-running", Status: StatusRunning.ID(), LastActivity: at(0)},
		// Written by a newer claude-deck: it may be running, so it is not ours to remove.
		{ID: "old-unknown", Status: "bogus", LastActivity: at(0)},
	} {
		if err := m.store.Insert(r); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}
	m.pruneOldSessions()

	recs, _ := m.store.List()
	var ids []string
	for _, r := range recs {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	if want := []string{"closed-later", "old-closing", "old-running", "old-unknown"}; !slices.Equal(ids, want) {
		t.Errorf("remaining = %v, want %v", ids, want)
	}
}

// A pruned session cannot be resumed, so its workspace and the runtime's records
// about it go with the row.
func TestPruneOldSessions_DiscardsWorkspace(t *testing.T) {
	const snapshot = "log --no-graph --color=never -r @ -T change_id"
	const snapshotParent = "log --no-graph --color=never -r @- -T change_id"

	tests := []struct {
		name          string
		workspaceName string // the pruned row's WorkspaceName
		direct        bool   // the pruned row ran without a workspace
		newestName    string // the Name of the row that stays
		jjLogFails    bool
		wantDir       bool
		wantJJ        []string
		wantForgotten bool
	}{
		{
			name:          "session that still has its workspace",
			workspaceName: "ws",
			newestName:    "other",
			wantDir:       false,
			wantJJ:        []string{snapshot, snapshotParent, "--ignore-working-copy workspace forget ws"},
			wantForgotten: true,
		},
		{
			name:          "closed session: the workspace is already gone from the row",
			workspaceName: "",
			newestName:    "other",
			wantDir:       true,
			wantJJ:        nil,
			wantForgotten: true,
		},
		{
			name:          "a remaining row has the same workspace",
			workspaceName: "ws",
			newestName:    "ws",
			wantDir:       true,
			wantJJ:        nil,
			wantForgotten: false,
		},
		{
			name:          "snapshot fails: the workspace is kept",
			workspaceName: "ws",
			newestName:    "other",
			jjLogFails:    true,
			wantDir:       true,
			wantJJ:        []string{snapshot},
			wantForgotten: false,
		}, {
			// Its name matches a workspace directory, which is not its own.
			name:          "direct session: nothing is removed or forgotten",
			direct:        true,
			newestName:    "other",
			wantDir:       true,
			wantJJ:        nil,
			wantForgotten: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newTestManager(t)
			m.config.MaxSessions = 1

			jjCalls := useFakeJJ(t, m, tt.jjLogFails)

			repo := t.TempDir()
			wsRoot := m.ws().root(repo, "ws")
			if err := os.MkdirAll(wsRoot, 0o755); err != nil {
				t.Fatal(err)
			}
			// The workspace and what is below it are forgotten, a sibling is not.
			forgotten := false
			m.config.ForgetProjectsFunc = func(match func(dir string) bool, dryRun bool) (int, error) {
				forgotten = match(wsRoot) && match(filepath.Join(wsRoot, "sub")) && !match(wsRoot+"x") && !dryRun
				return 0, nil
			}
			at := func(sec int64) time.Time { return time.Unix(1_700_000_000+sec, 0) }
			for _, r := range []store.Record{
				{ID: "newest", Name: tt.newestName, RepoPath: repo, Status: StatusCompleted.ID(), LastActivity: at(9)},
				func() store.Record {
					r := store.Record{ID: "old", Name: "ws", RepoPath: repo, WorkspaceName: tt.workspaceName, Status: StatusCompleted.ID(), LastActivity: at(1)}
					if tt.direct {
						r.Isolation, r.WorkspacePath = store.IsolationDirect, repo
					}
					return r
				}(),
			} {
				if err := m.store.Insert(r); err != nil {
					t.Fatalf("Insert: %v", err)
				}
			}

			m.pruneOldSessions()

			if _, err := m.store.Get("old"); err == nil {
				t.Error("old row was not pruned")
			}
			_, statErr := os.Stat(wsRoot)
			if gotDir := statErr == nil; gotDir != tt.wantDir {
				t.Errorf("workspace directory exists = %v, want %v", gotDir, tt.wantDir)
			}
			if gotJJ := jjCalls(); !slices.Equal(gotJJ, tt.wantJJ) {
				t.Errorf("jj calls = %q, want %q", gotJJ, tt.wantJJ)
			}
			if forgotten != tt.wantForgotten {
				t.Errorf("forgotten = %v, want %v", forgotten, tt.wantForgotten)
			}
		})
	}
}

// useFakeJJ makes m run a jj that only records its arguments, creates the
// directory for `jj workspace add --name NAME PATH`, prints "rev<REV>" for
// `jj log -r REV`, and fails `jj log` when logFails is set. The returned function reads the calls so far.
func useFakeJJ(t *testing.T, m *Manager, logFails bool) func() []string {
	t.Helper()
	jjLog := filepath.Join(t.TempDir(), "jj.log")
	fakeJJ := filepath.Join(t.TempDir(), "jj")
	script := "#!/bin/sh\necho \"$*\" >> \"$FAKE_JJ_LOG\"\n" +
		"if [ \"$1\" = workspace ] && [ \"$2\" = add ]; then mkdir -p \"$5\"; fi\n" +
		"if [ \"$1\" = log ]; then [ \"$FAKE_JJ_LOG_EXIT\" = 0 ] && echo \"rev$5\"; exit \"$FAKE_JJ_LOG_EXIT\"; fi\n"
	if err := os.WriteFile(fakeJJ, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_JJ_LOG", jjLog)
	t.Setenv("FAKE_JJ_LOG_EXIT", "0")
	if logFails {
		t.Setenv("FAKE_JJ_LOG_EXIT", "1")
	}
	m.config.JJ = &jj.Runner{Command: fakeJJ}
	return func() []string {
		data, err := os.ReadFile(jjLog)
		if err != nil {
			return nil
		}
		return strings.Split(strings.TrimSpace(string(data)), "\n")
	}
}

// A fork records the context it left from, so the session tree can attach it
// there even after the source session moves on with /clear.
func TestForkSession_RecordsForkedFrom(t *testing.T) {
	m, _ := newTestManager(t)
	useFakeJJ(t, m, false)
	src := createPlainSession(t, m)
	if err := RecordSessionStart(m.store, src.ID, "ctx-1", SourceStartup); err != nil {
		t.Fatalf("RecordSessionStart: %v", err)
	}
	m.Reload()

	fork, err := m.ForkSession(context.Background(), src.ID, "", nil)
	if err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	if r := mustGet(t, m.store, fork.ID); r.Status != StatusStarting.ID() || r.LaunchedAt == nil || r.LaunchingAt != nil {
		t.Errorf("fork: status=%q launched=%v launching=%v, want starting with a launch time", r.Status, r.LaunchedAt, r.LaunchingAt)
	}
	if err := RecordSessionStart(m.store, src.ID, "ctx-2", SourceClear); err != nil {
		t.Fatalf("RecordSessionStart: %v", err)
	}
	m.Reload()

	if got := mustGet(t, m.store, fork.ID).ForkedFrom; got != "ctx-1" {
		t.Errorf("store ForkedFrom = %q, want ctx-1", got)
	}
	if got := m.GetSession(fork.ID).Snapshot().ForkedFrom; got != "ctx-1" {
		t.Errorf("snapshot ForkedFrom = %q, want ctx-1", got)
	}
	if got := mustGet(t, m.store, src.ID).ForkedFrom; got != "" {
		t.Errorf("source ForkedFrom = %q, want empty", got)
	}
}

// A fork continues the source's latest conversation, after its /clear.
func TestForkSession_ResumesLatestConversation(t *testing.T) {
	m, be := newTestManager(t)
	useFakeJJ(t, m, false)
	src := createPlainSession(t, m)
	for _, start := range []struct {
		id     ClaudeSessionID
		source string
	}{{"ctx-1", SourceStartup}, {"ctx-2", SourceClear}} {
		if err := RecordSessionStart(m.store, src.ID, start.id, start.source); err != nil {
			t.Fatalf("RecordSessionStart: %v", err)
		}
	}
	m.Reload()

	if _, err := m.ForkSession(context.Background(), src.ID, "", nil); err != nil {
		t.Fatalf("ForkSession: %v", err)
	}
	args := be.started[len(be.started)-1].Args
	if i := slices.Index(args, "--resume"); i < 0 || i+1 >= len(args) || args[i+1] != "ctx-2" {
		t.Errorf("args %q do not resume ctx-2", args)
	}
}

// A source without a conversation is refused before anything is made.
func TestForkSession_WithoutConversation(t *testing.T) {
	m, be := newTestManager(t)
	jjCalls := useFakeJJ(t, m, false)
	src := createPlainSession(t, m)

	if _, err := m.ForkSession(context.Background(), src.ID, "hi", nil); err == nil {
		t.Fatal("ForkSession without a conversation succeeded")
	}
	if len(be.started) != 1 {
		t.Errorf("started %d processes, want only the source", len(be.started))
	}
	recs, err := m.store.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(recs) != 1 {
		t.Errorf("store has %d rows, want only the source", len(recs))
	}
	for _, c := range jjCalls() {
		if strings.HasPrefix(c, "workspace add") {
			t.Errorf("a workspace was made: %q", c)
		}
	}
}

func TestCollectGarbage(t *testing.T) {
	const snapshot = "log --no-graph --color=never -r @ -T change_id"
	const snapshotParent = "log --no-graph --color=never -r @- -T change_id"
	const forgetOrphan = "--ignore-working-copy workspace forget orphan"
	old := time.Now().Add(-2 * time.Hour)

	tests := []struct {
		name       string
		dryRun     bool
		jjLogFails bool
		// wantLeft are the workspace names still on disk afterwards.
		wantLeft     []string
		wantReported []string
		wantJJ       []string
		// wantForgotten are the project records the runtime is asked to drop.
		wantForgotten []string
	}{
		{
			name:          "removes workspaces without a row",
			wantLeft:      []string{"fresh", "owned"},
			wantReported:  []string{"orphan", "plain"},
			wantJJ:        []string{snapshot, snapshotParent, forgetOrphan},
			wantForgotten: []string{"gone", "gone/sub", "orphan", "plain"},
		},
		{
			name:          "dry run removes nothing",
			dryRun:        true,
			wantLeft:      []string{"fresh", "orphan", "owned", "plain"},
			wantReported:  []string{"orphan", "plain"},
			wantJJ:        nil,
			wantForgotten: []string{"gone", "gone/sub", "orphan", "plain"},
		},
		{
			name:          "snapshot fails: the workspace is removed anyway",
			jjLogFails:    true,
			wantLeft:      []string{"fresh", "owned"},
			wantReported:  []string{"orphan", "plain"},
			wantJJ:        []string{snapshot, forgetOrphan},
			wantForgotten: []string{"gone", "gone/sub", "orphan", "plain"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newTestManager(t)
			jjCalls := useFakeJJ(t, m, tt.jjLogFails)

			repo := t.TempDir()
			repoDir := filepath.Dir(m.ws().root(repo, "x"))
			// owned: a closed session's row has this name. orphan: a jj workspace with no row.
			// plain: no row and not a jj workspace. fresh: no row yet, just created.
			for _, name := range []string{"owned", "orphan", "plain", "fresh"} {
				if err := os.MkdirAll(filepath.Join(repoDir, name), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Mkdir(filepath.Join(repoDir, "orphan", ".jj"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"owned", "orphan", "plain"} {
				if err := os.Chtimes(filepath.Join(repoDir, name), old, old); err != nil {
					t.Fatal(err)
				}
			}
			if err := m.store.Insert(store.Record{ID: "s", Name: "owned", RepoPath: repo, Status: StatusCompleted.ID()}); err != nil {
				t.Fatalf("Insert: %v", err)
			}

			// Records the runtime holds: for each workspace, for one that is already
			// gone (and a directory below it), and for directories outside the workspaces.
			candidates := []string{"fresh", "gone", "gone/sub", "orphan", "owned", "plain"}
			var forgotten []string
			var forgetDryRun bool
			m.config.ForgetProjectsFunc = func(match func(dir string) bool, dryRun bool) (int, error) {
				forgetDryRun = dryRun
				for _, c := range candidates {
					if match(filepath.Join(repoDir, c)) {
						forgotten = append(forgotten, c)
					}
				}
				if match(repo) || match(repoDir) || match(m.config.DataDir) {
					t.Error("a directory that is not a workspace matched")
				}
				return len(forgotten), nil
			}

			report, err := CollectGarbage(m.store, m.config, tt.dryRun)
			if err != nil {
				t.Fatalf("CollectGarbage: %v", err)
			}

			entries, err := os.ReadDir(repoDir)
			if err != nil {
				t.Fatal(err)
			}
			var left []string
			for _, e := range entries {
				left = append(left, e.Name())
			}
			if !slices.Equal(left, tt.wantLeft) {
				t.Errorf("left on disk = %v, want %v", left, tt.wantLeft)
			}
			var reported []string
			for _, ws := range report.Workspaces {
				reported = append(reported, filepath.Base(ws.Path))
				if ws.Warning != "" {
					t.Errorf("%s: warning %q", ws.Path, ws.Warning)
				}
			}
			if !slices.Equal(reported, tt.wantReported) {
				t.Errorf("reported = %v, want %v", reported, tt.wantReported)
			}
			if gotJJ := jjCalls(); !slices.Equal(gotJJ, tt.wantJJ) {
				t.Errorf("jj calls = %q, want %q", gotJJ, tt.wantJJ)
			}
			if !slices.Equal(forgotten, tt.wantForgotten) {
				t.Errorf("forgotten = %v, want %v", forgotten, tt.wantForgotten)
			}
			if report.ForgottenProjects != len(tt.wantForgotten) || report.DryRun != tt.dryRun || forgetDryRun != tt.dryRun {
				t.Errorf("report = %+v (forget dryRun %v), want %d forgotten, dry run %v", report, forgetDryRun, len(tt.wantForgotten), tt.dryRun)
			}
		})
	}
}

func TestPersistAll(t *testing.T) {
	m, _ := newTestManager(t)
	sess := createPlainSession(t, m)
	// The process that created the session wrote a bookmark after this TUI loaded the row.
	if _, err := otherProcess(t, m).Update(string(sess.ID), func(r *store.Record) error {
		r.BookmarkName = "feat/x"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sess.mu.Lock()
	sess.BookmarkName = ""
	sess.mu.Unlock()
	sess.ApplyFileActivity(time.Unix(1_800_000_000, 0))

	m.PersistAll()

	r := mustGet(t, m.store, sess.ID)
	if !r.LastActivity.Equal(time.Unix(1_800_000_000, 0)) {
		t.Errorf("LastActivity = %v, want the in-memory value", r.LastActivity)
	}
	if r.BookmarkName != "feat/x" {
		t.Errorf("BookmarkName = %q, overwritten by the empty in-memory value", r.BookmarkName)
	}
}

func TestKill_RefusedWhileLaunching(t *testing.T) {
	m, _ := newTestManager(t)
	now := time.Now()
	if err := m.store.Insert(store.Record{ID: "s", Status: StatusIdle.ID(), LaunchingAt: &now}); err != nil {
		t.Fatalf("Insert: %v", err)
	}
	m.Reload()
	if _, err := m.Kill("s"); !errors.Is(err, ErrLaunching) {
		t.Errorf("Kill error = %v, want ErrLaunching", err)
	}
}

func TestWatchStore_ReloadsOnOtherProcessWrite(t *testing.T) {
	m, _ := newTestManager(t)
	sess := createPlainSession(t, m)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.WatchStore(ctx)

	if err := RecordHookStatus(otherProcess(t, m), sess.ID, ActivityRunning, Wait{}); err != nil {
		t.Fatalf("RecordHookStatus: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for sess.ShownStatus() != StatusRunning {
		if time.Now().After(deadline) {
			t.Fatal("WatchStore did not pick up the other process's write")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLoadExisting_DeletedDirectory(t *testing.T) {
	m, _ := newTestManager(t)
	finishedAt := time.Unix(1_700_000_000, 0)
	deletedPath := filepath.Join(t.TempDir(), "nonexistent-workspace")
	existingPath := t.TempDir()
	for _, r := range []store.Record{
		{ID: "deleted-dir", RepoPath: "/repo", WorkspacePath: deletedPath, Status: StatusCompleted.ID(), FinishedAt: &finishedAt},
		{ID: "existing-dir", RepoPath: "/repo", WorkspacePath: existingPath, Status: StatusCompleted.ID(), FinishedAt: &finishedAt},
		// close removed the workspace; the repository is what is checked, and it exists.
		{ID: "removed-ws", Name: "ws", RepoPath: existingPath, Isolation: store.IsolationWorkspace, Status: StatusCompleted.ID(), FinishedAt: &finishedAt},
	} {
		if err := m.store.Insert(r); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}

	if err := m.LoadExisting(); err != nil {
		t.Fatalf("LoadExisting: %v", err)
	}

	got := m.GetSession("deleted-dir").Snapshot()
	if got.Status != StatusError || !strings.Contains(got.ErrorMessage, deletedPath) {
		t.Errorf("deleted-dir: status=%v message=%q", got.Status, got.ErrorMessage)
	}
	// FinishedAt は元の値を保持（上書きしない）
	if got.FinishedAt == nil || !got.FinishedAt.Equal(finishedAt) {
		t.Errorf("FinishedAt = %v, want the original %v", got.FinishedAt, finishedAt)
	}
	if s := m.GetSession("existing-dir").ShownStatus(); s != StatusCompleted {
		t.Errorf("existing-dir status = %v, want Completed", s)
	}
	if s := m.GetSession("removed-ws").ShownStatus(); s != StatusCompleted {
		t.Errorf("removed-ws status = %v, want Completed", s)
	}
}

func TestLoadExisting_RemovesDuplicatesAndPrunesFinished(t *testing.T) {
	m, _ := newTestManager(t)
	m.config.MaxSessions = 2
	at := func(sec int64) time.Time { return time.Unix(1_700_000_000+sec, 0) }
	for _, r := range []store.Record{
		{ID: "long-chain", SessionChain: []string{"a", "b"}, Status: StatusCompleted.ID(), LastActivity: at(1)},
		{ID: "dup-of-a", SessionChain: []string{"a"}, Status: StatusCompleted.ID(), LastActivity: at(5)},
		{ID: "newest", SessionChain: []string{"c"}, Status: StatusCompleted.ID(), LastActivity: at(9)},
		{ID: "old-finished", SessionChain: []string{"d"}, Status: StatusCompleted.ID(), LastActivity: at(0)},
		{ID: "old-running", SessionChain: []string{"e"}, Status: StatusRunning.ID(), PID: 1, LastActivity: at(0)},
	} {
		if err := m.store.Insert(r); err != nil {
			t.Fatalf("Insert: %v", err)
		}
	}

	if err := m.LoadExisting(); err != nil {
		t.Fatalf("LoadExisting: %v", err)
	}

	recs, _ := m.store.List()
	var ids []string
	for _, r := range recs {
		ids = append(ids, r.ID)
	}
	want := []string{"long-chain", "newest", "old-running"}
	if !slices.Equal(ids, want) {
		t.Errorf("remaining sessions = %v, want %v", ids, want)
	}
}

func TestOpenStore_MigratesLegacyJSON(t *testing.T) {
	dataDir := t.TempDir()
	legacy := legacySessionsDir(dataDir)
	if err := os.MkdirAll(legacy, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"deck1.json":  `{"id":"deck1","name":"anna-1234","repo_path":"/repo","session_chain":["c1","c2"],"status":3,"pid":42}`,
		"ext.json":    `{"id":"ext","name":"ext","status":6}`,
		"broken.json": `{`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(legacy, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	st, err := OpenStore(dataDir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()

	recs, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("migrated %d sessions, want 1 (external and broken ones skipped): %+v", len(recs), recs)
	}
	r := recs[0]
	if r.ID != "deck1" || r.Status != StatusCompleted.ID() || !slices.Equal(r.SessionChain, []string{"c1", "c2"}) || r.PID != 42 {
		t.Errorf("migrated record = %+v", r)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("legacy directory still at %s (err=%v)", legacy, err)
	}
}
