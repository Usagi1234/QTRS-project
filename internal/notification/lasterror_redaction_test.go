package notification

import (
	"fmt"
	"strings"
	"testing"
)

// The dispatcher stores a failed send's error as last_error via
// errString -> RedactSecrets (dispatcher.go) and MarkRetry -> truncateErr ->
// RedactSecrets (outbox.go). The integration legs run against a 127.0.0.1
// endpoint, so no credential-shaped text can ever appear there and an assertion
// made at that level could not fail. These cases feed deterministic
// secret-bearing errors through the ACTUAL redactor instead. Pure: no DB, no
// network, no clock.

func TestLastErrorRedactionOnSecretBearingErrors(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		secret  string // must not survive
		wantSub string // must appear
	}{
		{
			name:    "webhook_url",
			raw:     `Post "https://discord.com/api/webhooks/123456789012345678/abcDEF-ghiJKL_mnoPQR": dial tcp: i/o timeout`,
			secret:  "abcDEF-ghiJKL_mnoPQR",
			wantSub: "[REDACTED_WEBHOOK]",
		},
		{
			name:    "webhookapp_host",
			raw:     "unexpected status from https://discordapp.com/api/webhooks/42/zzTOPsecretVALUE",
			secret:  "zzTOPsecretVALUE",
			wantSub: "[REDACTED_WEBHOOK]",
		},
		{
			name:    "bearer_header_echo",
			raw:     "request rejected: Authorization: Bearer eyJhbGciOi.J9fake.Signature123",
			secret:  "eyJhbGciOi.J9fake.Signature123",
			wantSub: "Bearer [REDACTED]",
		},
		{
			name:    "token_kv",
			raw:     "dsn error: token=qtrs-live-9f3a2b not accepted",
			secret:  "qtrs-live-9f3a2b",
			wantSub: "token=[REDACTED]",
		},
		{
			name:    "password_kv",
			raw:     "pgx connect: password: hunter2-not-real host=127.0.0.1",
			secret:  "hunter2-not-real",
			wantSub: "password=[REDACTED]",
		},
		{
			name:    "api_key_kv",
			raw:     "upstream refused api_key=AKIAFAKEKEYVALUE1234",
			secret:  "AKIAFAKEKEYVALUE1234",
			wantSub: "api_key=[REDACTED]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// errString is exactly what Dispatcher.RunOnce persists.
			got := errString(fmt.Errorf("%s", tc.raw))
			if strings.Contains(got, tc.secret) {
				t.Fatalf("errString leaked the secret: %q", got)
			}
			if !strings.Contains(got, tc.wantSub) {
				t.Fatalf("errString = %q, want it to contain %q", got, tc.wantSub)
			}
			// truncateErr is what MarkRetry/MarkPermanent write into last_error.
			stored := truncateErr(tc.raw)
			if strings.Contains(stored, tc.secret) {
				t.Fatalf("truncateErr leaked the secret: %q", stored)
			}
			if !strings.Contains(stored, tc.wantSub) {
				t.Fatalf("truncateErr = %q, want it to contain %q", stored, tc.wantSub)
			}
			if strings.TrimSpace(stored) == "" {
				t.Fatal("truncateErr returned empty text; failures must stay diagnosable")
			}
		})
	}
}

func TestLastErrorTruncationKeepsRedaction(t *testing.T) {
	long := strings.Repeat("x", 600) + " token=should-not-survive"
	stored := truncateErr(long)
	if len(stored) > 500 {
		t.Fatalf("truncateErr returned %d bytes, want <= 500", len(stored))
	}
	// These two cases prove the secret is ABSENT and the 500-byte cap holds,
	// whether the secret sits beyond the cut or inside the kept prefix. They do
	// NOT distinguish the ORDER of redaction and truncation: a secret past the
	// cut would also be gone if it had merely been cropped.
	if strings.Contains(stored, "should-not-survive") {
		t.Fatalf("secret survived truncation: %q", stored)
	}
	if strings.Contains(truncateErr("token=should-not-survive "+strings.Repeat("y", 600)), "should-not-survive") {
		t.Fatal("secret survived when it fell inside the kept prefix")
	}
	if errString(nil) != "" {
		t.Fatal("errString(nil) must be empty")
	}
}
