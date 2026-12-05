package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pomesaka/claude-deck/internal/session"
	"github.com/pomesaka/claude-deck/internal/store"
	"github.com/pomesaka/claude-deck/internal/tmux"
)

// How long `restart` of the caller's own session waits for its turn to end.
const (
	turnEndPoll    = 2 * time.Second
	turnEndTimeout = 30 * time.Minute
)

// restartLogName is the file in the data directory the after-turn restarts
// write what they did to: they have no terminal of their own.
const restartLogName = "restart.log"

// RestartInfo is the JSON `restart` prints.
type RestartInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Timing is when the session restarts: now, or after_turn of its own turn.
	Timing string `json:"timing"`
	// Result is what the command did (restartResult).
	Result string `json:"result"`
	// Log is where a scheduled restart writes what it did.
	Log string `json:"log,omitempty"`
}

// What `restart` did, for RestartInfo.Result.
const (
	resultRestarted = "restarted" // the session runs in a new process
	resultScheduled = "scheduled" // a detached process restarts it after its turn
	resultDryRun    = "dry_run"   // it would restart, and nothing was stopped
)

// restartResult is what `restart` does with a session that may restart.
// WHY 自分のセッションを今すぐ止めない: 打った CLI はそのウィンドウの中で動いていて、ターンの途中で落ちる。
func restartResult(timing session.RestartTiming, dryRun bool) string {
	switch {
	case dryRun:
		return resultDryRun
	case timing == session.RestartAfterTurn:
		return resultScheduled
	}
	return resultRestarted
}

func parseRestartArgs(args []string) (cliRequest, error) {
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: claude-deck restart [--dry-run] <ID|NAME>")
		fmt.Fprintln(fs.Output(), "Stops the session's process, keeping its workspace, and resumes the same conversation in a new process.")
		fmt.Fprintln(fs.Output(), "Another session restarts only while it waits for input with an empty prompt, as send types only then.")
		fmt.Fprintln(fs.Output(), "This session ($"+session.EnvSessionID+") restarts after its turn ends, as send --self.")
		fmt.Fprintln(fs.Output(), "  -dry-run\tcheck whether the session would restart, without restarting it")
	}
	dryRun := fs.Bool("dry-run", false, "")
	// after-turn is what restart of one's own session runs, detached: wait for
	// the turn to end, then restart. Not for typing by hand, so not in Usage.
	afterTurn := fs.Bool("after-turn", false, "")
	if err := fs.Parse(args); err != nil {
		return cliRequest{}, err
	}
	if fs.NArg() != 1 || fs.Arg(0) == "" {
		fs.Usage()
		return cliRequest{}, fmt.Errorf("restart: specify exactly one session ID or name")
	}
	if *afterTurn && *dryRun {
		return cliRequest{}, fmt.Errorf("restart: --after-turn cannot go with --dry-run")
	}
	return cliRequest{Op: "restart", Target: fs.Arg(0), DryRun: *dryRun, AfterTurn: *afterTurn}, nil
}

// runRestart runs `claude-deck restart`.
func runRestart(ctx context.Context, req cliRequest, mgr *session.Manager, st *store.Store, runner *tmux.Runner, dataDir string) error {
	if req.AfterTurn {
		return restartAfterTurn(ctx, mgr, st, runner, session.DeckSessionID(req.Target))
	}
	self := session.DeckSessionID(os.Getenv(session.EnvSessionID))
	sess, err := mgr.FindSession(req.Target)
	if err != nil {
		return err
	}
	s := sess.Snapshot()
	if err := session.CheckRestartOnScreen(runner, s, self); err != nil {
		return err
	}
	timing := session.RestartTimingOf(s, self)
	info := RestartInfo{ID: string(s.ID), Name: s.Name, Timing: string(timing), Result: restartResult(timing, req.DryRun)}
	switch info.Result {
	case resultScheduled:
		logPath, err := startRestartAfterTurn(dataDir, s.ID)
		if err != nil {
			return err
		}
		info.Log = logPath
	case resultRestarted:
		if err := mgr.Restart(ctx, s.ID); err != nil {
			return err
		}
	}
	return printJSON(info)
}

// startRestartAfterTurn starts `restart --after-turn id` detached from the
// session's window, writing to restart.log in dataDir, and returns the log's path.
// WHY 切り離す: 自分のセッションを止めると tmux がウィンドウごとプロセスを落とすので、
// ウィンドウの中で待つプロセスは再開まで生き残れない。Setsid で端末から外し、SIGHUP を受けないようにする。
// WHY ターンの後に止める: ターンの途中で止めると、動いているツールの結果が会話に残らない。
// send --self の文がターンの後に流れるのに揃える。
func startRestartAfterTurn(dataDir string, id session.DeckSessionID) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("finding this binary: %w", err)
	}
	logPath := filepath.Join(dataDir, restartLogName)
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("opening %s: %w", logPath, err)
	}
	defer f.Close()
	cmd := exec.Command(exe, "restart", "--after-turn", string(id))
	cmd.Stdout, cmd.Stderr = f, f
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("starting the restart after the turn: %w", err)
	}
	fmt.Fprintf(f, "%s %s: waiting for the turn to end (pid %d)\n", time.Now().Format(time.RFC3339), id, cmd.Process.Pid)
	return logPath, cmd.Process.Release()
}

// restartAfterTurn waits for the turn of id to end, checks it again as
// another session's restart, and restarts it. It writes one line of what it
// did, for restart.log.
// WHY 失敗しても nil を返す: 失敗はここで 1 行に書いた。返すと main が同じ失敗をもう 1 行書く。
// 終了コードを読む人はいない（切り離して起動したため）。
func restartAfterTurn(ctx context.Context, mgr *session.Manager, st *store.Store, runner *tmux.Runner, id session.DeckSessionID) error {
	err := func() error {
		if _, err := session.WaitTurnEnd(st, id, turnEndPoll, turnEndTimeout); err != nil {
			return err
		}
		// 待つ間に次のターンが始まったり、利用者が入力欄へ打ち始めたりしたかもしれないので、
		// 読み直して、ほかのセッションと同じに見直す。
		s, err := session.FindStored(st, string(id))
		if err != nil {
			return err
		}
		if err := session.CheckRestartOnScreen(runner, s, ""); err != nil {
			return err
		}
		return mgr.Restart(ctx, id)
	}()
	stamp := time.Now().Format(time.RFC3339)
	if err != nil {
		fmt.Printf("%s %s: not restarted: %v\n", stamp, id, err)
		return nil
	}
	fmt.Printf("%s %s: restarted\n", stamp, id)
	return nil
}
