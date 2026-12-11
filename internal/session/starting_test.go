package session

import (
	"testing"
	"time"
)

func TestViewStarting(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	ago := func(d time.Duration) *time.Time { at := now.Add(-d); return &at }
	tests := []struct {
		name       string
		status     Status
		launchedAt *time.Time
		reason     string
		kind       WaitKind
		wantStatus Status
		wantReason string
		wantKind   WaitKind
	}{
		{"just launched", StatusStarting, ago(0), "", "", StatusStarting, "", ""},
		{"exactly the timeout", StatusStarting, ago(startingTimeout), "", "", StatusStarting, "", ""},
		{"past the timeout", StatusStarting, ago(startingTimeout + time.Nanosecond), "", "", StatusWaitingAction, StartingStalledReason, WaitLaunch},
		{"no launch time", StatusStarting, nil, "", "", StatusStarting, "", ""},
		{"idle long after its launch", StatusIdle, ago(time.Hour), "", "", StatusIdle, "", ""},
		{"running long after its launch", StatusRunning, ago(time.Hour), "", "", StatusRunning, "", ""},
		{"waiting action keeps its own wait", StatusWaitingAction, ago(time.Hour), "run it", WaitCommand, StatusWaitingAction, "run it", WaitCommand},
		{"completed", StatusCompleted, ago(time.Hour), "", "", StatusCompleted, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ViewStarting(Snapshot{ID: "s", Status: tt.status, LaunchedAt: tt.launchedAt, StatusReason: tt.reason, WaitKind: tt.kind}, now)
			if got.Status != tt.wantStatus || got.StatusReason != tt.wantReason || got.WaitKind != tt.wantKind {
				t.Errorf("got (%s, %q, %q), want (%s, %q, %q)", got.Status.ID(), got.StatusReason, got.WaitKind, tt.wantStatus.ID(), tt.wantReason, tt.wantKind)
			}
		})
	}
}
