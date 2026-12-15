package agentruntime

import "testing"

// Only a runtime with hooks reports that its launch is over; the deck waits in
// Starting for nothing else.
func TestProvider_ReportsLaunch(t *testing.T) {
	tests := []struct {
		provider Provider
		want     bool
	}{
		{ProviderClaude, true},
		{ProviderCodex, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.provider), func(t *testing.T) {
			if got := tt.provider.ReportsLaunch(); got != tt.want {
				t.Errorf("ReportsLaunch() = %v, want %v", got, tt.want)
			}
		})
	}
}
