package session

import (
	"slices"
	"strings"
	"testing"

	"github.com/pomesaka/claude-deck/internal/store"
)

func TestSetClaudeArgs(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		args    []string
		wantErr string // substring of the error, "" for success
		wantID  string
	}{
		{"by ID", "id-a", []string{"--mcp-config", "/c.json"}, "", "id-a"},
		{"by name", "anna-8cc7", []string{"--verbose"}, "", "id-a"},
		{"nil removes them", "id-b", nil, "", "id-b"},
		{"a finished session, for its next launch", "id-done", []string{"--verbose"}, "", "id-done"},
		{"unknown session", "nobody", []string{"--verbose"}, "session not found", ""},
		{"name shared by two sessions", "twin-0000", []string{"--verbose"}, "ambiguous", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, err := store.Open(t.TempDir())
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer st.Close()
			for _, r := range []store.Record{
				{ID: "id-a", Name: "anna-8cc7", Status: "idle"},
				{ID: "id-b", Name: "emiri-78fb", Status: "idle", ClaudeArgs: []string{"--old"}},
				{ID: "id-c", Name: "twin-0000", Status: "idle"},
				{ID: "id-d", Name: "twin-0000", Status: "idle"},
				{ID: "id-done", Name: "sana-0000", Status: "completed"},
			} {
				if err := st.Insert(r); err != nil {
					t.Fatalf("Insert: %v", err)
				}
			}

			snap, err := SetClaudeArgs(st, tt.key, tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("SetClaudeArgs() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("SetClaudeArgs(): %v", err)
			}
			stored, err := st.Get(tt.wantID)
			if err != nil {
				t.Fatal(err)
			}
			found, err := FindStored(st, tt.wantID)
			if err != nil {
				t.Fatal(err)
			}
			for what, got := range map[string][]string{"returned": snap.ClaudeArgs, "stored": stored.ClaudeArgs, "found": found.ClaudeArgs} {
				if !slices.Equal(got, tt.args) {
					t.Errorf("%s args = %q, want %q", what, got, tt.args)
				}
			}
			if snap.ID != DeckSessionID(tt.wantID) {
				t.Errorf("returned session %s, want %s", snap.ID, tt.wantID)
			}
		})
	}
}
