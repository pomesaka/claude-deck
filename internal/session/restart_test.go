package session

import (
	"errors"
	"testing"
	"time"
)

func TestCheckRestart(t *testing.T) {
	empty := InputBox{Found: true}
	halfTyped := InputBox{Found: true, Typed: "fix the"}
	tests := []struct {
		name       string
		id         DeckSessionID
		status     Status
		noChain    bool
		box        InputBox
		want       error
		wantTiming RestartTiming
	}{
		// Another session: as send.
		{"idle with an empty prompt", "t", StatusIdle, false, empty, nil, RestartNow},
		{"waiting_action with an empty prompt", "t", StatusWaitingAction, false, empty, nil, RestartNow},
		{"running", "t", StatusRunning, false, empty, ErrSendBusy, RestartNow},
		{"subagent_running", "t", StatusSubagentRunning, false, empty, ErrSendBusy, RestartNow},
		{"waiting_approval", "t", StatusWaitingApproval, false, empty, ErrSendBusy, RestartNow},
		{"waiting_answer", "t", StatusWaitingAnswer, false, empty, ErrSendBusy, RestartNow},
		{"starting", "t", StatusStarting, false, empty, ErrSendBusy, RestartNow},
		{"unknown has no known process", "t", StatusUnknown, false, empty, ErrSendNoProcess, RestartNow},
		{"completed has no process", "t", StatusCompleted, false, empty, ErrSendNoProcess, RestartNow},
		{"error has no process", "t", StatusError, false, empty, ErrSendNoProcess, RestartNow},
		{"half-typed text", "t", StatusIdle, false, halfTyped, ErrSendHalfTyped, RestartNow},
		{"no prompt on the screen", "t", StatusIdle, false, InputBox{}, ErrSendNoPrompt, RestartNow},
		{"no conversation to resume", "t", StatusIdle, true, empty, ErrNoConversation, RestartNow},
		// The caller's own session: as send --self, after the turn.
		{"self while running", "self", StatusRunning, false, empty, nil, RestartAfterTurn},
		{"self while a subagent runs", "self", StatusSubagentRunning, false, empty, nil, RestartAfterTurn},
		{"self while idle", "self", StatusIdle, false, empty, nil, RestartAfterTurn},
		{"self while waiting_approval", "self", StatusWaitingApproval, false, empty, ErrSendBusy, RestartAfterTurn},
		{"self while waiting_answer", "self", StatusWaitingAnswer, false, empty, ErrSendBusy, RestartAfterTurn},
		{"self with half-typed text", "self", StatusRunning, false, halfTyped, ErrSendHalfTyped, RestartAfterTurn},
		{"self with no prompt on the screen", "self", StatusRunning, false, InputBox{}, ErrSendNoPrompt, RestartAfterTurn},
		{"self completed", "self", StatusCompleted, false, empty, ErrSendNoProcess, RestartAfterTurn},
		{"self with no conversation", "self", StatusRunning, true, empty, ErrNoConversation, RestartAfterTurn},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := Snapshot{ID: tt.id, Origin: OriginDeck, Status: tt.status, RuntimeSessionID: "claude-1"}
			if tt.noChain {
				s.RuntimeSessionID = ""
			}
			err := CheckRestart(s, "self", tt.box)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("CheckRestart() = %v, want %v", err, tt.want)
			}
			if got := RestartTimingOf(s, "self"); got != tt.wantTiming {
				t.Errorf("RestartTimingOf() = %q, want %q", got, tt.wantTiming)
			}
		})
	}
}

// Outside claude-deck there is no self, so every session is another one.
func TestRestartTimingOf_OutsideDeck(t *testing.T) {
	if got := RestartTimingOf(Snapshot{ID: "t"}, ""); got != RestartNow {
		t.Errorf("RestartTimingOf(no self) = %q, want %q", got, RestartNow)
	}
}

func TestNextTurnWait(t *testing.T) {
	deadline := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	before := deadline.Add(-time.Nanosecond)
	tests := []struct {
		name   string
		status Status
		now    time.Time
		want   turnWait
	}{
		{"running waits", StatusRunning, before, turnWaitMore},
		{"a running subagent waits", StatusSubagentRunning, before, turnWaitMore},
		{"waiting_approval waits: the turn goes on after it", StatusWaitingApproval, before, turnWaitMore},
		{"waiting_answer waits", StatusWaitingAnswer, before, turnWaitMore},
		{"idle ends the wait", StatusIdle, before, turnWaitEnded},
		{"waiting_action ends the wait", StatusWaitingAction, before, turnWaitEnded},
		{"idle at the deadline still ends the wait", StatusIdle, deadline, turnWaitEnded},
		{"completed gives up", StatusCompleted, before, turnWaitGone},
		{"error gives up", StatusError, before, turnWaitGone},
		{"running at the deadline times out", StatusRunning, deadline, turnWaitTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nextTurnWait(tt.status, tt.now, deadline); got != tt.want {
				t.Errorf("nextTurnWait(%s) = %d, want %d", tt.status.ID(), got, tt.want)
			}
		})
	}
}
