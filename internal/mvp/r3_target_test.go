package mvp

// r3 offline tests for R2-F. No target is contacted.

import (
	"crypto/tls"
	"crypto/x509"
	"testing"
)

func TestR3ClientTLSProofRequiresAVerifiedHandshakeForThePinnedHost(t *testing.T) {
	host := "ep-example.eu-central-1.aws.neon.tech"
	chain := [][]*x509.Certificate{{&x509.Certificate{}}}
	good := tls.ConnectionState{HandshakeComplete: true, VerifiedChains: chain, ServerName: host, Version: tls.VersionTLS13}
	if err := verifyClientTLS(good, host); err != nil {
		t.Fatalf("a verified handshake for the pinned host was refused: %v", err)
	}
	for name, st := range map[string]tls.ConnectionState{
		"incomplete":   {VerifiedChains: chain, ServerName: host, Version: tls.VersionTLS13},
		"unverified":   {HandshakeComplete: true, ServerName: host, Version: tls.VersionTLS13},
		"other host":   {HandshakeComplete: true, VerifiedChains: chain, ServerName: "evil.neon.tech", Version: tls.VersionTLS13},
		"old protocol": {HandshakeComplete: true, VerifiedChains: chain, ServerName: host, Version: tls.VersionTLS11},
	} {
		if verifyClientTLS(st, host) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestR3TargetContractRefusesWeakOrFallbackDSNs(t *testing.T) {
	tgt := RecordingTarget{Host: "ep-example.eu-central-1.aws.neon.tech", Database: "qtrs", Role: "qtrs_demo", Port: 5432}
	base := "postgres://qtrs_demo@ep-example.eu-central-1.aws.neon.tech:5432/qtrs?sslmode="
	if _, err := tgt.connection(base + "verify-full"); err != nil {
		t.Fatalf("verify-full for the pinned target was refused: %v", err)
	}
	for _, mode := range []string{"require", "prefer", "disable", "verify-ca", "allow"} {
		if _, err := tgt.connection(base + mode); err == nil {
			t.Errorf("sslmode=%s accepted", mode)
		}
	}
	pooled := RecordingTarget{Host: "ep-example-pooler.eu-central-1.aws.neon.tech", Database: "qtrs", Role: "qtrs_demo", Port: 5432}
	if _, err := pooled.connection("postgres://qtrs_demo@ep-example-pooler.eu-central-1.aws.neon.tech:5432/qtrs?sslmode=verify-full"); err == nil {
		t.Error("a pooler host was accepted")
	}
	if _, err := tgt.connection("postgres://other@ep-example.eu-central-1.aws.neon.tech:5432/qtrs?sslmode=verify-full"); err == nil {
		t.Error("a different role was accepted")
	}
}
