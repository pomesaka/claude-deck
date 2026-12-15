package session

import (
	"testing"
	"time"

	"github.com/pomesaka/claude-deck/internal/store"
)

// The hooks the process reports its state with end a launch; context, which
// comes from a Mod event that may arrive during the trust prompt, does not.
func TestHookEntriesAndStarting(t *testing.T) {
	tests := []struct {
		name string
		// chain is the row's session chain before the hook: a resumed launch already has one.
		chain  []string
		record func(st *store.Store, id DeckSessionID) error
		want   Status
		// stamped: whether the entry stamps active_at.
		stamped bool
	}{
		{"status", nil, func(st *store.Store, id DeckSessionID) error {
			return RecordHookStatus(st, id, ActivityRunning, Wait{})
		}, StatusRunning, true},
		{"session-start", nil, func(st *store.Store, id DeckSessionID) error {
			return RecordSessionStart(st, id, "c1", SourceStartup)
		}, StatusIdle, true},
		// The chain does not change, and the launch still ends.
		{"session-start of a resume", []string{"c1"}, func(st *store.Store, id DeckSessionID) error {
			return RecordSessionStart(st, id, "c1", SourceResume)
		}, StatusIdle, true},
		{"context", nil, func(st *store.Store, id DeckSessionID) error {
			return RecordContext(st, id, new(1000), 200_000)
		}, StatusStarting, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := OpenStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			launched := time.Now()
			if err := st.Insert(store.Record{ID: "s", Status: StatusStarting.ID(), LaunchedAt: &launched, SessionChain: tt.chain}); err != nil {
				t.Fatal(err)
			}
			if err := tt.record(st, "s"); err != nil {
				t.Fatal(err)
			}
			r := mustGet(t, st, "s")
			if r.Status != tt.want.ID() || (r.ActiveAt != nil) != tt.stamped {
				t.Errorf("status = %q active_at = %v, want %q, stamped %v", r.Status, r.ActiveAt, tt.want.ID(), tt.stamped)
			}
		})
	}
}
