// Package store persists deck session metadata in SQLite.
//
// The store is the source of truth shared by every claude-deck process: the TUI,
// the CLI subcommands, and the hook commands run from inside Claude Code
// sessions. Every mutation is a read-modify-write inside a
// BEGIN IMMEDIATE transaction, so concurrent writers from different processes
// never lose each other's updates.
package store

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// FileName is the basename of the SQLite database under the data directory.
const FileName = "deck.db"

// ErrNotFound is returned when no record has the requested ID.
var ErrNotFound = errors.New("session not found")

// Record is one deck session row. The store does not interpret the values;
// the session package owns their meaning (Status is a session.Status ID string).
type Record struct {
	ID   string
	Name string
	// Alias is a label the user or the session itself gave the session, shown in
	// place of Name. Empty when none was given.
	Alias         string
	RepoPath      string
	RepoName      string
	WorkspacePath string
	WorkspaceName string
	SubProjectDir string
	// Isolation is IsolationDirect or IsolationWorkspace: whether the session
	// runs in a jj workspace claude-deck made. Never empty on a read row.
	Isolation    string
	SessionChain []string
	// ForkedFrom is the runtime session ID this session was forked from: an
	// element of another record's SessionChain, or empty when it is not a fork.
	ForkedFrom   string
	Status       string
	FinishedAt   *time.Time
	PID          int
	ErrorMessage string
	// StatusReason is why the session waits on the user, while Status is
	// waiting_action. Empty in any other status.
	StatusReason string
	// WaitKind is what the waiting_action session waits for (session.WaitKind);
	// empty in any other status, and on rows written before the column existed.
	WaitKind string
	// ActiveAt is the last time the session's process reported anything
	// through a hook; nil on rows no hook has written since the column existed.
	ActiveAt      *time.Time
	TerminalTitle string
	BookmarkName  string

	LastJJRevision       string
	LastJJParentRevision string

	Prompt         string
	PermissionMode string
	StartedAt      time.Time
	LastActivity   time.Time

	// ClosingAt is set while a close (TUI x / CLI close) is in progress.
	// It guards against two processes closing the same session at once.
	ClosingAt *time.Time
	// LaunchingAt is set from the moment a launch (new / fork / resume) claims the
	// row until its process has started.
	LaunchingAt *time.Time
	// LaunchedAt is the last time claude-deck started the session's process.
	// Unlike LaunchingAt it stays after the launch: it times the Starting status.
	// nil on rows not launched since the column existed.
	LaunchedAt *time.Time
	// Pinned keeps the session in the group at the bottom of the list.
	Pinned bool

	// ContextTokens and ContextWindow are the context window's fill and size
	// as Claude Code last measured them; nil until measured. 0 is a measurement.
	ContextTokens *int
	ContextWindow *int
	// Compactions is how many times the current Claude Code session compacted
	// its conversation; nil when it is not known.
	Compactions *int
	// ClaudeArgs are the runtime arguments added to this session's launches
	// only, after the project's; nil when none.
	ClaudeArgs []string
}

const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	id                          TEXT PRIMARY KEY,
	name                        TEXT NOT NULL DEFAULT '',
	repo_path                   TEXT NOT NULL DEFAULT '',
	repo_name                   TEXT NOT NULL DEFAULT '',
	workspace_path              TEXT NOT NULL DEFAULT '',
	workspace_name              TEXT NOT NULL DEFAULT '',
	sub_project_dir             TEXT NOT NULL DEFAULT '',
	session_chain               TEXT NOT NULL DEFAULT '[]',
	status                      TEXT NOT NULL,
	finished_at                 INTEGER,
	pid                         INTEGER NOT NULL DEFAULT 0,
	error_message               TEXT NOT NULL DEFAULT '',
	terminal_title              TEXT NOT NULL DEFAULT '',
	bookmark_name               TEXT NOT NULL DEFAULT '',
	last_jj_revision            TEXT NOT NULL DEFAULT '',
	last_jj_parent_revision     TEXT NOT NULL DEFAULT '',
	prompt                      TEXT NOT NULL DEFAULT '',
	permission_mode             TEXT NOT NULL DEFAULT '',
	started_at                  INTEGER NOT NULL DEFAULT 0,
	last_activity               INTEGER NOT NULL DEFAULT 0,
	closing_at                  INTEGER,
	launching_at                INTEGER,
	forked_from                 TEXT NOT NULL DEFAULT '',
	alias                       TEXT NOT NULL DEFAULT '',
	pinned                      INTEGER NOT NULL DEFAULT 0,
	isolation                   TEXT NOT NULL DEFAULT '',
	status_reason               TEXT NOT NULL DEFAULT '',
	context_tokens              INTEGER,
	context_window              INTEGER,
	compactions                 INTEGER,
	wait_kind                   TEXT NOT NULL DEFAULT '',
	active_at                   INTEGER,
	claude_args                 TEXT NOT NULL DEFAULT '[]',
	launched_at                 INTEGER
);`

// Values of the isolation column.
const (
	IsolationDirect    = "direct"
	IsolationWorkspace = "workspace"
)

// LegacyIsolation infers the isolation of a row written before the column
// existed, or by a binary that does not know it, from the workspace columns:
// a row with a workspace name has its workspace; a row with neither a
// workspace name nor a path had its workspace removed by close (a direct
// session always has its directory as the path); anything else is direct.
// It is the only place this rule lives: migrate fills the column with it, and
// a read row with an empty column gets it too.
func LegacyIsolation(name, workspaceName, workspacePath string) string {
	if workspaceName != "" || (workspacePath == "" && name != "") {
		return IsolationWorkspace
	}
	return IsolationDirect
}

// addedColumns are the columns added after the first release of the schema, in
// the order they were added. A database created before a column existed gets it
// from migrate; a new one gets it from schema.
// 列を足すときは schema と columns にも足す。
// WHY 使わなくなった列を既存の DB から消さない: 書き込みは columns の列だけを指定するので、
// 残っていても既定値が入るだけで害が無い（トークン数とコストの 5 列が該当する）。
var addedColumns = []struct{ name, ddl string }{
	{"forked_from", "forked_from TEXT NOT NULL DEFAULT ''"},
	{"alias", "alias TEXT NOT NULL DEFAULT ''"},
	{"pinned", "pinned INTEGER NOT NULL DEFAULT 0"},
	{"isolation", "isolation TEXT NOT NULL DEFAULT ''"},
	{"status_reason", "status_reason TEXT NOT NULL DEFAULT ''"},
	{"context_tokens", "context_tokens INTEGER"},
	{"context_window", "context_window INTEGER"},
	{"compactions", "compactions INTEGER"},
	{"wait_kind", "wait_kind TEXT NOT NULL DEFAULT ''"},
	{"active_at", "active_at INTEGER"},
	{"claude_args", "claude_args TEXT NOT NULL DEFAULT '[]'"},
	{"launched_at", "launched_at INTEGER"},
}

const columns = `id, name, repo_path, repo_name, workspace_path, workspace_name, sub_project_dir,
	session_chain, status, finished_at, pid, error_message, terminal_title, bookmark_name,
	last_jj_revision, last_jj_parent_revision, prompt, permission_mode, started_at, last_activity,
	closing_at, launching_at, forked_from, alias, pinned, isolation, status_reason,
	context_tokens, context_window, compactions, wait_kind, active_at, claude_args, launched_at`

// upsert writes one row: it inserts it, or, when the ID exists, updates the
// columns this binary knows.
// WHY INSERT OR REPLACE でなく ON CONFLICT DO UPDATE: REPLACE は行を消して入れ直すので、
// この版が知らない列（より新しい版が足した列）が既定値に戻る。TUI を動かしたまま CLI を
// 更新すると、新しい CLI が書いた列を古い TUI が消すことになる。UPDATE は名指しした列しか
// 触らないので、知らない列はそのまま残る。
var upsert = func() string {
	names := strings.Split(columns, ",")
	sets := make([]string, 0, len(names))
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
		if names[i] != "id" {
			sets = append(sets, names[i]+" = excluded."+names[i])
		}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?, ", len(names)), ", ")
	return "INSERT INTO sessions (" + strings.Join(names, ", ") + ") VALUES (" + placeholders + ")" +
		" ON CONFLICT(id) DO UPDATE SET " + strings.Join(sets, ", ")
}()

// Store is a handle to the session database. Safe for concurrent use.
type Store struct {
	db *sql.DB
	// versionConn is a dedicated connection for PRAGMA data_version.
	// WHY 専用の接続: data_version は接続ごとの値で、「その接続以外」がコミットしたときだけ変わる。
	// 書き込みと同じプールの接続で読むと、どの接続に当たるかで値が飛び、変更を取りこぼす。
	versionConn *sql.Conn
}

// Open opens (creating if needed) the database under dataDir.
func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating data dir: %w", err)
	}
	return OpenPath(filepath.Join(dataDir, FileName))
}

// OpenPath opens the database at path.
func OpenPath(path string) (*Store, error) {
	// WHY _txlock=immediate: 読んでから書くトランザクションを DEFERRED で始めると、
	// 2 プロセスが同時に読んだ後どちらかの書き込みが SQLITE_BUSY で失敗する（busy_timeout も効かない）。
	// IMMEDIATE なら開始時点で書き込みロックを取り、後続は busy_timeout の範囲で待つ。
	// modernc.org/sqlite v1.60.1 で、DEFERRED にすると TestStore_ConcurrentUpdatesFromTwoHandles が
	// 0.01 秒で "database is locked (517)" になることを確認した（2026-10-09）。
	dsn := "file:" + path + "?_txlock=immediate" +
		"&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening store: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating schema: %w", err)
	}
	if _, err := db.Exec(sentSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("creating the sent_texts table: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrating schema: %w", err)
	}
	conn, err := db.Conn(context.Background())
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("opening version connection: %w", err)
	}
	return &Store{db: db, versionConn: conn}, nil
}

// migrate adds the columns of addedColumns that the sessions table lacks.
//
// WHY 先にトランザクションの外で確かめる: db.Begin は _txlock=immediate で書き込みロックを取る。
// hook はツール呼び出しのたびに store を開くので、足す列が無い普通の起動でロックを取ると、
// 読むだけのコマンド（list）まで書き込み中のプロセスを待ち、busy_timeout を過ぎると開けずに失敗する。
// WAL では読み取りは書き込みを待たない（TestStore_OpenAndReadDoNotWaitForAWriter）。
// WHY 足すときは 1 つのトランザクションで確認し直す: TUI・CLI・hook が同時に開く。2 つ目のプロセスは
// 1 つ目のコミットを待ち、追加済みの列を見て何もしない。
// 列を足す前のバイナリが同時に動いていてもよい: 書き込みは知っている列だけを更新する（upsert）。
// 注意: alias の列を足した版までは INSERT OR REPLACE で書いていた。その版以前の TUI が動いている間は、
// その TUI が書いた行の新しい列が既定値に戻る。
func migrate(db *sql.DB) error {
	if missing, err := missingColumns(db); err != nil || len(missing) == 0 {
		return err
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	missing, err := missingColumns(tx)
	if err != nil {
		return err
	}
	for _, ddl := range missing {
		if _, err := tx.Exec("ALTER TABLE sessions ADD COLUMN " + ddl); err != nil {
			return fmt.Errorf("adding column: %s: %w", ddl, err)
		}
	}
	if err := fillIsolation(tx); err != nil {
		return fmt.Errorf("filling isolation: %w", err)
	}
	return tx.Commit()
}

// fillIsolation writes LegacyIsolation into the rows whose isolation is empty.
// Rows written later by a binary that does not know the column also get the
// rule when read (scanAll), so this only makes the column explicit.
func fillIsolation(tx *sql.Tx) error {
	rows, err := tx.Query("SELECT id, name, workspace_name, workspace_path FROM sessions WHERE isolation = ''")
	if err != nil {
		return err
	}
	type fill struct{ id, value string }
	var fills []fill
	for rows.Next() {
		var id, name, wsName, wsPath string
		if err := rows.Scan(&id, &name, &wsName, &wsPath); err != nil {
			rows.Close()
			return err
		}
		fills = append(fills, fill{id, LegacyIsolation(name, wsName, wsPath)})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, f := range fills {
		if _, err := tx.Exec("UPDATE sessions SET isolation = ? WHERE id = ?", f.value, f.id); err != nil {
			return err
		}
	}
	return nil
}

// missingColumns returns the DDL of the addedColumns the sessions table lacks.
func missingColumns(q querier) ([]string, error) {
	rows, err := q.Query("SELECT name FROM pragma_table_info('sessions')")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	have := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var missing []string
	for _, c := range addedColumns {
		if !have[c.name] {
			missing = append(missing, c.ddl)
		}
	}
	return missing, nil
}

// Close releases the database.
func (s *Store) Close() error {
	_ = s.versionConn.Close()
	return s.db.Close()
}

// DataVersion returns a value that changes whenever another connection
// (including other processes) commits a change.
func (s *Store) DataVersion() (int64, error) {
	var v int64
	err := s.versionConn.QueryRowContext(context.Background(), "PRAGMA data_version").Scan(&v)
	return v, err
}

// Get returns the record with the given ID, or ErrNotFound.
func (s *Store) Get(id string) (Record, error) {
	return get(s.db, id)
}

// List returns all records.
func (s *Store) List() ([]Record, error) {
	return list(s.db)
}

// Insert adds a new record. It fails if the ID already exists.
func (s *Store) Insert(r Record) error {
	return s.Tx(func(tx *Tx) error {
		if _, err := tx.Get(r.ID); err == nil {
			return fmt.Errorf("session %s already exists", r.ID)
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		return tx.Put(r)
	})
}

// Update reads the record, applies fn, and writes it back in one transaction.
// If fn returns an error, nothing is written and the error is returned.
func (s *Store) Update(id string, fn func(r *Record) error) (Record, error) {
	var out Record
	err := s.Tx(func(tx *Tx) error {
		r, err := tx.Get(id)
		if err != nil {
			return err
		}
		if err := fn(&r); err != nil {
			return err
		}
		out = r
		return tx.Put(r)
	})
	return out, err
}

// Delete removes the record. Deleting a missing record is not an error.
func (s *Store) Delete(id string) error {
	_, err := s.db.Exec("DELETE FROM sessions WHERE id = ?", id)
	return err
}

// Tx runs fn inside a write transaction. Use it when a change depends on other
// records (e.g. uniqueness checks across sessions).
func (s *Store) Tx(fn func(tx *Tx) error) error {
	sqlTx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(&Tx{tx: sqlTx}); err != nil {
		_ = sqlTx.Rollback()
		return err
	}
	return sqlTx.Commit()
}

// Tx is a write transaction handed to Store.Tx callbacks.
type Tx struct {
	tx *sql.Tx
}

// Get returns the record with the given ID, or ErrNotFound.
func (t *Tx) Get(id string) (Record, error) { return get(t.tx, id) }

// List returns all records.
func (t *Tx) List() ([]Record, error) { return list(t.tx) }

// Delete removes the record.
func (t *Tx) Delete(id string) error {
	_, err := t.tx.Exec("DELETE FROM sessions WHERE id = ?", id)
	return err
}

// Put inserts or replaces the record.
func (t *Tx) Put(r Record) error {
	chain := r.SessionChain
	if chain == nil {
		chain = []string{}
	}
	chainJSON, err := json.Marshal(chain)
	if err != nil {
		return fmt.Errorf("marshaling session chain: %w", err)
	}
	args := r.ClaudeArgs
	if args == nil {
		args = []string{}
	}
	argsJSON, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("marshaling claude args: %w", err)
	}
	_, err = t.tx.Exec(upsert,
		r.ID, r.Name, r.RepoPath, r.RepoName, r.WorkspacePath, r.WorkspaceName, r.SubProjectDir,
		string(chainJSON), r.Status, nullableTime(r.FinishedAt), r.PID, r.ErrorMessage, r.TerminalTitle, r.BookmarkName,
		r.LastJJRevision, r.LastJJParentRevision, r.Prompt, r.PermissionMode, unixNano(r.StartedAt), unixNano(r.LastActivity),
		nullableTime(r.ClosingAt), nullableTime(r.LaunchingAt), r.ForkedFrom, r.Alias, r.Pinned, r.Isolation, r.StatusReason,
		nullableInt(r.ContextTokens), nullableInt(r.ContextWindow), nullableInt(r.Compactions), r.WaitKind, nullableTime(r.ActiveAt), string(argsJSON),
		nullableTime(r.LaunchedAt),
	)
	return err
}

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func get(q querier, id string) (Record, error) {
	rows, err := q.Query("SELECT "+columns+" FROM sessions WHERE id = ?", id)
	if err != nil {
		return Record{}, err
	}
	recs, err := scanAll(rows)
	if err != nil {
		return Record{}, err
	}
	if len(recs) == 0 {
		return Record{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return recs[0], nil
}

func list(q querier) ([]Record, error) {
	rows, err := q.Query("SELECT " + columns + " FROM sessions ORDER BY id")
	if err != nil {
		return nil, err
	}
	return scanAll(rows)
}

func scanAll(rows *sql.Rows) ([]Record, error) {
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var (
			r                       Record
			chainJSON, argsJSON     string
			finishedAt, closingAt   sql.NullInt64
			launchingAt             sql.NullInt64
			startedAt, lastActivity int64
			contextTokens           sql.NullInt64
			contextWindow           sql.NullInt64
			compactions             sql.NullInt64
			activeAt                sql.NullInt64
			launchedAt              sql.NullInt64
		)
		if err := rows.Scan(
			&r.ID, &r.Name, &r.RepoPath, &r.RepoName, &r.WorkspacePath, &r.WorkspaceName, &r.SubProjectDir,
			&chainJSON, &r.Status, &finishedAt, &r.PID, &r.ErrorMessage, &r.TerminalTitle, &r.BookmarkName,
			&r.LastJJRevision, &r.LastJJParentRevision, &r.Prompt, &r.PermissionMode, &startedAt, &lastActivity,
			&closingAt, &launchingAt, &r.ForkedFrom, &r.Alias, &r.Pinned, &r.Isolation, &r.StatusReason,
			&contextTokens, &contextWindow, &compactions, &r.WaitKind, &activeAt, &argsJSON,
			&launchedAt,
		); err != nil {
			return nil, err
		}
		if r.Isolation == "" {
			r.Isolation = LegacyIsolation(r.Name, r.WorkspaceName, r.WorkspacePath)
		}
		if err := json.Unmarshal([]byte(chainJSON), &r.SessionChain); err != nil {
			return nil, fmt.Errorf("session %s: parsing session chain: %w", r.ID, err)
		}
		if len(r.SessionChain) == 0 {
			r.SessionChain = nil
		}
		if err := json.Unmarshal([]byte(argsJSON), &r.ClaudeArgs); err != nil {
			return nil, fmt.Errorf("session %s: parsing claude args: %w", r.ID, err)
		}
		if len(r.ClaudeArgs) == 0 {
			r.ClaudeArgs = nil
		}
		r.FinishedAt = timePtr(finishedAt)
		r.ClosingAt = timePtr(closingAt)
		r.LaunchingAt = timePtr(launchingAt)
		r.StartedAt = fromUnixNano(startedAt)
		r.LastActivity = fromUnixNano(lastActivity)
		r.ContextTokens = intPtr(contextTokens)
		r.ContextWindow = intPtr(contextWindow)
		r.Compactions = intPtr(compactions)
		r.ActiveAt = timePtr(activeAt)
		r.LaunchedAt = timePtr(launchedAt)
		out = append(out, r)
	}
	return out, rows.Err()
}

// WHY UnixNano の整数で持つ: 文字列の時刻はドライバの書式設定に依存し、比較・並べ替えも面倒になる。
// ゼロ値の time.Time は 0 として保存し、読み戻すときにゼロ値へ戻す。
func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromUnixNano(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UnixNano()
}

// WHY NULL で持つ: 測っていない（古い deckmod、まだ応答が無い）と 0 を読み手が取り違えないようにする。
func nullableInt(n *int) any {
	if n == nil {
		return nil
	}
	return *n
}

func intPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	return new(int(n.Int64))
}

func timePtr(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := time.Unix(0, n.Int64)
	return &t
}
