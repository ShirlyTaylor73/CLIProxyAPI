package auth

import (
	"net/http"
	"testing"
	"time"
)

func TestCodexTransientCooldownBounds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ cooldown, floor, least, most time.Duration }{
		{60 * time.Second, 0, 63 * time.Second, 66 * time.Second},
		{10 * time.Second, 100 * time.Second, 105 * time.Second, 110 * time.Second},
		{300 * time.Second, 100 * time.Second, 315 * time.Second, 330 * time.Second},
	} {
		if got := codexTransientCooldown(tt.cooldown, tt.floor, 0); got != tt.least {
			t.Errorf("shortest cooldown for %v, floor %v = %v, want %v", tt.cooldown, tt.floor, got, tt.least)
		}
		if got := codexTransientCooldown(tt.cooldown, tt.floor, 1); got != tt.most {
			t.Errorf("longest cooldown for %v, floor %v = %v, want %v", tt.cooldown, tt.floor, got, tt.most)
		}
	}
}

func TestCodexTransientCooldownOnFailure(t *testing.T) {
	t.Parallel()
	hint := func(value time.Duration) *time.Duration { return &value }
	const capacityBody = `{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"Selected model is at capacity"}}`
	quota := &Error{HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"type":"usage_limit_reached"}}`}
	overload := &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "overloaded"}
	capacity := &Error{Code: transientRateLimitErrorCode, HTTPStatus: http.StatusTooManyRequests, Message: capacityBody}
	for _, tt := range []struct {
		name, provider string
		err            *Error
		hint           *time.Duration
		seconds        int
		least, most    time.Duration
	}{
		{"default", "codex", overload, nil, 0, 63 * time.Second, 66 * time.Second},
		{"configured", "codex", overload, nil, 100, 105 * time.Second, 110 * time.Second},
		{"hint below the floor", "codex", overload, hint(time.Second), 100, 105 * time.Second, 110 * time.Second},
		{"hint above the floor", "codex", overload, hint(200 * time.Second), 100, 210 * time.Second, 220 * time.Second},
		{"hint without a floor", "codex", overload, hint(20 * time.Second), 0, 21 * time.Second, 22 * time.Second},
		{"capacity", "codex", capacity, hint(time.Second), 100, 105 * time.Second, 110 * time.Second},
		{"capacity, retry now", "codex", capacity, hint(0), 100, 0, 0},
		{"disabled", "codex", overload, hint(200 * time.Second), -1, 0, 0},
		{"quota reset", "codex", quota, hint(time.Hour), 100, time.Hour, time.Hour},
		{"other provider", "claude", overload, hint(20 * time.Second), 100, 20 * time.Second, 20 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			now := time.Unix(1_700_000_000, 0)
			check := func(scope string, deadline time.Time) {
				t.Helper()
				if tt.most == 0 {
					if !deadline.IsZero() {
						t.Errorf("%s cooldown = %v, want none", scope, deadline.Sub(now))
					}
					return
				}
				if got := deadline.Sub(now); got < tt.least || got > tt.most {
					t.Errorf("%s cooldown = %v, want %v to %v", scope, got, tt.least, tt.most)
				}
			}
			credential := &Auth{ID: "a", Provider: tt.provider}
			applyAuthFailureWithPolicy(credential, tt.err, tt.hint, now, false, tt.seconds)
			check("account", credential.NextRetryAfter)

			credential = &Auth{ID: "a", Provider: tt.provider}
			ApplyCredentialResult(credential, Result{AuthID: "a", Provider: tt.provider, Model: "m", Error: tt.err, RetryAfter: tt.hint}, now, CredentialResultPolicy{TransientErrorCooldownSeconds: tt.seconds})
			check("model", credential.ModelStates["m"].NextRetryAfter)
		})
	}
}
