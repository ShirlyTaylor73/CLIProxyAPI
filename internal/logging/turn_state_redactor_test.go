package logging

import (
	"bytes"
	"testing"
)

func TestTurnStateRedactor(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, input, want string }{
		{"header line", "X-Codex-Turn-State: secret,a==\nOther: 1\n", "X-Codex-Turn-State: [REDACTED]\nOther: 1\n"},
		{"already masked", "X-Codex-Turn-State: [REDACTED]\n", "X-Codex-Turn-State: [REDACTED]\n"},
		{"json string", `{"x-codex-turn-state":"secret","a":1}`, `{"x-codex-turn-state":"[REDACTED]","a":1}`},
		{"json array", `{"x-codex-turn-state": ["secret"],"a":1}`, `{"x-codex-turn-state": ["[REDACTED]"],"a":1}`},
		{"escaped character", `{"x-codex-turn-state":"sec\"ret\/x","a":1}`, `{"x-codex-turn-state":"[REDACTED]","a":1}`},
		{"nested json", `"{\"x-codex-turn-state\":\"secret\",\"a\":1}"`, `"{\"x-codex-turn-state\":\"[REDACTED]\",\"a\":1}"`},
		{"not a string", `{"x-codex-turn-state":null,"a":1}`, `{"x-codex-turn-state":null,"a":1}`},
		{"repeated prefix", `x-codex-x-codex-turn-state: secret`, `x-codex-x-codex-turn-state: [REDACTED]`},
		{"longer name", `x-codex-turn-state-count: 1`, `x-codex-turn-state-count: 1`},
		{"mentioned in text", `the x-codex-turn-state header`, `the x-codex-turn-state header`},
		{"two values", "x-codex-turn-state: a\nx-codex-turn-state: b\n", "x-codex-turn-state: [REDACTED]\nx-codex-turn-state: [REDACTED]\n"},
		{"empty header", "x-codex-turn-state: \nnext: 1\n", "x-codex-turn-state: \nnext: 1\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			for size := 1; size <= len(tt.input); size++ {
				var out bytes.Buffer
				writer := newTurnStateRedactor(&out)
				for rest := []byte(tt.input); len(rest) > 0; {
					n := min(size, len(rest))
					if written, errWrite := writer.Write(rest[:n]); errWrite != nil || written != n {
						t.Fatalf("Write() = %d, %v; want %d, nil", written, errWrite, n)
					}
					rest = rest[n:]
				}
				if out.String() != tt.want {
					t.Fatalf("chunk size %d: got %q, want %q", size, out.String(), tt.want)
				}
			}
		})
	}
}
