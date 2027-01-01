package internal

import (
	"net/http"
	"testing"
	"time"

	"github.com/df-mc/go-xsapi/v2/xal/internal/timestamp"
)

func TestTokenValidRequiresExpirationPastSkew(t *testing.T) {
	tests := []struct {
		name     string
		token    *Token[struct{}]
		expected bool
	}{
		{
			name:     "missing token",
			token:    &Token[struct{}]{NotAfter: time.Now().Add(time.Hour)},
			expected: false,
		},
		{
			name:     "expires inside skew",
			token:    &Token[struct{}]{Token: "token", NotAfter: time.Now().Add(expirationDelta / 2)},
			expected: false,
		},
		{
			name:     "expires after skew",
			token:    &Token[struct{}]{Token: "token", NotAfter: time.Now().Add(expirationDelta * 2)},
			expected: true,
		},
		{
			name:     "nil token",
			token:    nil,
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.token.Valid(); got != tt.expected {
				t.Fatalf("Valid() = %t, want %t", got, tt.expected)
			}
		})
	}
}

// ValidToken must compare against the server-synced Xbox clock when the local clock is skewed.
func TestTokenValidUsesServerSyncedClock(t *testing.T) {
	t.Cleanup(func() {
		timestamp.Update(http.Header{"Date": {time.Now().UTC().Format(http.TimeFormat)}})
	})
	// Simulate local clock 3 hours ahead of Xbox server time.
	serverNow := time.Now().UTC().Add(-3 * time.Hour)
	timestamp.Update(http.Header{"Date": {serverNow.Format(http.TimeFormat)}})

	// Token expires 1 hour after serverNow (which is 2 hours before local time.Now()).
	tok := &Token[struct{}]{Token: "tok", NotAfter: serverNow.Add(time.Hour)}
	if !tok.Valid() {
		t.Fatal("Valid() = false for token still valid under server clock")
	}
}
