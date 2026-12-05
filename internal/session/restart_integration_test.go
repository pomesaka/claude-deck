package session

import (
	"errors"
	"testing"
	"time"

	"github.com/pomesaka/claude-deck/internal/store"
)

// The restart check reads the input box from the session's tmux window.
func TestCheckRestartOnScreen(t *testing.T) {
	tests := []struct {
		name   string
		status string
		prompt string
		self   DeckSessionID
		want   error
	}{
		{"idle with an empty prompt", "idle", "❯ ", "", nil},
		{"half-typed text", "idle", "❯ fix the", "", ErrSendHalfTyped},
		{"this session mid-turn", "running", "❯ ", "abc", nil},
		{"this session with half-typed text", "running", "❯ draft", "abc", ErrSendHalfTyped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := sendStore(t, store.Record{Status: tt.status, SessionChain: []string{"claude-1"}})
			r := startTmux(t)
			fakePrompt(t, r, "abc", tt.prompt)
			s, err := FindStored(st, "abc")
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckRestartOnScreen(r, s, tt.self); !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Errorf("CheckRestartOnScreen() = %v, want %v", err, tt.want)
			}
		})
	}
}

// WaitTurnEnd follows the session's status in the store until its turn ends.
func TestWaitTurnEnd(t *testing.T) {
	tests := []struct {
		name string
		// then is the status another process writes while WaitTurnEnd waits, or "".
		then    string
		want    error
		wantNow Status
	}{
		{"returns once the turn ends", "idle", nil, StatusIdle},
		{"gives up when the process ends", "completed", ErrSendNoProcess, StatusCompleted},
		{"times out while the turn goes on", "", ErrTurnNotEnded, StatusRunning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := sendStore(t, store.Record{Status: "running", SessionChain: []string{"claude-1"}})
			if tt.then != "" {
				go func() {
					time.Sleep(50 * time.Millisecond)
					_, _ = st.Update("abc", func(r *store.Record) error { r.Status = tt.then; return nil })
				}()
			}
			s, err := WaitTurnEnd(st, "abc", 10*time.Millisecond, 500*time.Millisecond)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Fatalf("WaitTurnEnd() = %v, want %v", err, tt.want)
			}
			if s.Status != tt.wantNow {
				t.Errorf("status = %s, want %s", s.Status.ID(), tt.wantNow.ID())
			}
		})
	}
}
