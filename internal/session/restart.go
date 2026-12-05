package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pomesaka/claude-deck/internal/store"
	"github.com/pomesaka/claude-deck/internal/tmux"
)

// Why a session is not restarted.
var (
	ErrTurnNotEnded   = errors.New("the session's turn did not end in time")
	ErrNoConversation = errors.New("the session has no conversation to resume")
)

// RestartTiming is when a restart that CheckRestart accepted takes place.
type RestartTiming string

const (
	// RestartNow restarts the session at once: it is between turns.
	RestartNow RestartTiming = "now"
	// RestartAfterTurn restarts the caller's own session once its turn ends:
	// the caller's turn is the one running the restart.
	RestartAfterTurn RestartTiming = "after_turn"
)

// RestartTimingOf is when s restarts for a caller running in self.
func RestartTimingOf(s Snapshot, self DeckSessionID) RestartTiming {
	if self != "" && s.ID == self {
		return RestartAfterTurn
	}
	return RestartNow
}

// CheckRestart reports why s must not be restarted, or nil. self is the
// session the caller runs in ("" outside claude-deck).
//
// A restart ends the process the way typing into the prompt ends a turn, so
// it is refused when send would be: another session only between turns with
// an empty input box (CheckSend), the caller's own session as send --self
// (CheckSendSelf), but restarted after its turn instead of queued.
// WHY 打ちかけを断る: 再開した画面の入力欄は空になり、利用者が打っていた文が消える。
// WHY ダイアログの間を断る: 止めると、承認や回答を待っていた操作が答えのないまま切れる。
//
// WHY ID の無いセッションを断る: 再開する会話が無い。会話の記録の中身は Manager.Restart が止める前に見る。
func CheckRestart(s Snapshot, self DeckSessionID, box InputBox) error {
	if len(s.Chain()) == 0 {
		return fmt.Errorf("%w: %s", ErrNoConversation, s.ID)
	}
	if RestartTimingOf(s, self) == RestartAfterTurn {
		return CheckSendSelf(s, box)
	}
	if !s.Status.IsLive() {
		return fmt.Errorf("%w: %s is %s", ErrSendNoProcess, s.ID, s.Status.ID())
	}
	return CheckSend(s, self, box)
}

// CheckRestartOnScreen is CheckRestart with the input box read from s's screen.
func CheckRestartOnScreen(runner *tmux.Runner, s Snapshot, self DeckSessionID) error {
	return checkOnScreen(newTmuxBackend(runner), s, func(box InputBox) error {
		return CheckRestart(s, self, box)
	})
}

// turnWait is what WaitTurnEnd does after reading the session once.
type turnWait int

const (
	turnWaitMore turnWait = iota
	turnWaitEnded
	turnWaitGone    // the process ended: there is nothing to restart
	turnWaitTimeout // the deadline passed with the turn still going
)

// nextTurnWait decides what to do with a session in status s at now.
// WHY 承認や回答を待つ間も待ち続ける: それはターンの途中で、答えた後にターンの終わりが来る。
// WHY 終わったセッションでは諦める: 利用者が close したセッションを、勝手に起こさない。
func nextTurnWait(s Status, now, deadline time.Time) turnWait {
	switch {
	case acceptsInput(s):
		return turnWaitEnded
	case !s.IsLive():
		return turnWaitGone
	case !now.Before(deadline):
		return turnWaitTimeout
	}
	return turnWaitMore
}

// WaitTurnEnd reads the session from the store every interval until its turn
// has ended (it would accept typed input), and returns it then. It fails when
// the process ends first, or with ErrTurnNotEnded after timeout.
func WaitTurnEnd(st *store.Store, id DeckSessionID, every, timeout time.Duration) (Snapshot, error) {
	deadline := time.Now().Add(timeout)
	for {
		s, err := FindStored(st, string(id))
		if err != nil {
			return Snapshot{}, err
		}
		switch nextTurnWait(s.Status, time.Now(), deadline) {
		case turnWaitEnded:
			return s, nil
		case turnWaitGone:
			return s, fmt.Errorf("%w: %s is %s", ErrSendNoProcess, s.ID, s.Status.ID())
		case turnWaitTimeout:
			return s, fmt.Errorf("%w: %s is %s after %s", ErrTurnNotEnded, s.ID, s.Status.ID(), timeout)
		}
		time.Sleep(every)
	}
}

// Restart stops the session's process, keeping its workspace, and resumes the
// same conversation in a new process: the agent's runtime is started again,
// at the version now installed. Callers check CheckRestart first.
// When the resume fails, the session is left finished, as ResumeSession leaves it.
func (m *Manager) Restart(ctx context.Context, id DeckSessionID) error {
	if err := m.checkResumable(id); err != nil {
		return err
	}
	var res CloseResult
	if err := m.kill(id, &res, keepWorkspace); err != nil {
		return fmt.Errorf("stopping %s: %w", id, err)
	}
	if err := m.ResumeSession(ctx, id); err != nil {
		return fmt.Errorf("resuming %s: %w", id, err)
	}
	return nil
}

// checkResumable reports ErrNoConversation when, once its process ended, the
// session would have no conversation to resume: the one resume would take
// (the end of SessionChain after applyExited) holds no message.
// WHY 止める前に会話の記録を見る: 起動した直後や /clear の直後は、ID があっても会話の記録に
// メッセージが無く、--resume が失敗する。止めた後で分かると、動いていたセッションを失う。
func (m *Manager) checkResumable(id DeckSessionID) error {
	r, err := m.store.Get(string(id))
	if err != nil {
		return err
	}
	others, err := m.store.List()
	if err != nil {
		return err
	}
	applyExited(&r, others, m.usage.HasConversation, time.Now())
	if len(r.SessionChain) == 0 || !m.usage.HasConversation(r.SessionChain[len(r.SessionChain)-1]) {
		return fmt.Errorf("%w: %s", ErrNoConversation, id)
	}
	return nil
}
