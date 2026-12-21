package market

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// SimpleTargetFacts is what static prevalidation of a DSN established, with no
// connection of any kind.
type SimpleTargetFacts struct {
	Fingerprint        string `json:"fingerprint"`
	MatchesAllowlist   bool   `json:"matches_static_allowlist"`
	IsNeonHost         bool   `json:"host_is_neon_tech"`
	IsNeonDirect       bool   `json:"host_is_neon_direct_endpoint_not_pooler"`
	TLSVerifyFull      bool   `json:"tls_verify_full_enforced"`
	HostnameVerified   bool   `json:"tls_server_name_equals_host"`
	SuppliedSSLModeCls string `json:"supplied_sslmode_class"`
	// SingleDialTarget records that the parsed configuration contains exactly
	// ONE possible dial target: no fallback host, no alternate port.
	SingleDialTarget bool `json:"single_dial_target_no_fallback"`
}

// requireSingleAllowlistedTarget rejects any parsed configuration that could
// dial anything other than the one allowlisted endpoint.
//
// Review finding SRT-01: comparing only the first host let a keyword DSN such
// as `host=allowed,other` pass while pgx kept the second host as a FALLBACK
// target, which `pgx.ConnectConfig` may dial if the first attempt fails. The
// effective PARSED configuration is now inspected, not just the supplied
// string, and a fallback is refused outright rather than compared.
//
// This also closes host synthesis from the environment: pgx applies PG* and
// PGSERVICE defaults while parsing, so the comparison below is made against
// the values that would actually be dialled.
func requireSingleAllowlistedTarget(cc *pgx.ConnConfig, cfg *SimpleBackfillConfig) error {
	if cc == nil {
		return fmt.Errorf("%w: no connection configuration was built", ErrTargetNotAllowlisted)
	}
	if n := len(cc.Fallbacks); n > 0 {
		return fmt.Errorf("%w: the connection configuration carries %d fallback dial target(s); "+
			"exactly one allowlisted endpoint is permitted and no fallback is accepted", ErrTargetNotAllowlisted, n)
	}
	if cc.Port == 0 {
		return fmt.Errorf("%w: the connection configuration has no explicit port", ErrTargetNotAllowlisted)
	}
	if TargetFingerprintOf(cc.Host, cc.Port, cc.Database, cc.User) != cfg.Fingerprint() {
		return fmt.Errorf("%w: the effective dial target is not the configured identity", ErrTargetNotAllowlisted)
	}
	return nil
}

// multiHostSupplied reports whether the supplied DSN text names more than one
// host or port. It is a pre-parse guard, so the refusal does not depend on how
// a driver chose to expand the value.
func multiHostSupplied(dsn string) bool {
	lower := strings.ToLower(dsn)
	if strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://") {
		rest := dsn[strings.Index(dsn, "//")+2:]
		if i := strings.IndexAny(rest, "/?"); i >= 0 {
			rest = rest[:i]
		}
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			rest = rest[at+1:]
		}
		return strings.Contains(rest, ",")
	}
	for _, part := range strings.Fields(dsn) {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "host", "port", "hostaddr":
			if strings.Contains(v, ",") {
				return true
			}
		}
	}
	return false
}

// PrevalidateSimpleTarget validates a supplied DSN against the configured
// static allowlist BEFORE anything dials.
//
// It performs no name synthesis and no fallback: the host, port, database and
// role must already be exactly the allowlisted ones. A Neon target must be a
// direct endpoint and must verify the certificate and the host name in full.
// The DSN value itself is never returned in an error, printed or logged.
func PrevalidateSimpleTarget(dsn string, cfg *SimpleBackfillConfig) (SimpleTargetFacts, string, error) {
	var f SimpleTargetFacts
	trimmed := strings.TrimSpace(dsn)
	if multiHostSupplied(trimmed) {
		return f, "", fmt.Errorf("%w: the supplied DSN names more than one host or port; "+
			"exactly one allowlisted endpoint is permitted", ErrTargetNotAllowlisted)
	}
	cc, err := pgx.ParseConfig(trimmed)
	if err != nil {
		return f, "", fmt.Errorf("%w: the supplied DSN is unparseable", ErrTargetNotAllowlisted)
	}
	if n := len(cc.Fallbacks); n > 0 {
		return f, "", fmt.Errorf("%w: the supplied DSN expands to %d fallback dial target(s)",
			ErrTargetNotAllowlisted, n)
	}
	port := cc.Port
	if port == 0 {
		// No default is invented for an allowlisted target: an absent port is
		// a mismatch, not something to guess.
		return f, "", fmt.Errorf("%w: the supplied DSN has no explicit port", ErrTargetNotAllowlisted)
	}
	f.Fingerprint = TargetFingerprintOf(cc.Host, port, cc.Database, cc.User)
	f.IsNeonHost = strings.HasSuffix(strings.ToLower(cc.Host), ".neon.tech")
	f.IsNeonDirect = f.IsNeonHost && !strings.Contains(strings.ToLower(cc.Host), "-pooler")
	f.SuppliedSSLModeCls = sslModeClassOf(trimmed)

	want := cfg.Fingerprint()
	if f.Fingerprint != want {
		return f, "", fmt.Errorf("%w: the supplied identity is not the configured one", ErrTargetNotAllowlisted)
	}
	f.MatchesAllowlist = true

	effective := trimmed
	if f.IsNeonHost || cfg.Target.RequireNeonDirectTLS {
		if !f.IsNeonDirect {
			return f, "", fmt.Errorf("%w: a Neon target must be the DIRECT endpoint, not the pooler", ErrTargetNotAllowlisted)
		}
		if f.SuppliedSSLModeCls == "insecure_or_opportunistic" {
			return f, "", fmt.Errorf("%w: the supplied DSN requests an insecure TLS mode", ErrTargetNotAllowlisted)
		}
		// Strengthen to verify-full on the connection only. Nothing on disk is
		// rewritten, and verification is never disabled.
		effective = withSSLMode(trimmed, "verify-full")
		vc, verr := pgx.ParseConfig(effective)
		if verr != nil {
			return f, "", fmt.Errorf("%w: the effective connection configuration could not be built", ErrTargetNotAllowlisted)
		}
		if vc.TLSConfig == nil || vc.TLSConfig.InsecureSkipVerify {
			return f, "", fmt.Errorf("%w: certificate verification is not active", ErrTargetNotAllowlisted)
		}
		if vc.TLSConfig.ServerName != vc.Host {
			return f, "", fmt.Errorf("%w: the TLS server name does not equal the target host", ErrTargetNotAllowlisted)
		}
		f.TLSVerifyFull, f.HostnameVerified = true, true
	}
	// The EFFECTIVE parsed configuration — the one that would actually be
	// dialled — must itself be the single allowlisted target.
	ec, eerr := pgx.ParseConfig(effective)
	if eerr != nil {
		return f, "", fmt.Errorf("%w: the effective connection configuration could not be built", ErrTargetNotAllowlisted)
	}
	if err := requireSingleAllowlistedTarget(ec, cfg); err != nil {
		return f, "", err
	}
	f.SingleDialTarget = true
	return f, effective, nil
}

func sslModeClassOf(dsn string) string {
	mode := ""
	switch {
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		if i := strings.Index(dsn, "sslmode="); i >= 0 {
			rest := dsn[i+len("sslmode="):]
			if j := strings.IndexAny(rest, "&"); j >= 0 {
				rest = rest[:j]
			}
			mode = rest
		}
	default:
		for _, part := range strings.Fields(dsn) {
			if strings.HasPrefix(part, "sslmode=") {
				mode = strings.TrimPrefix(part, "sslmode=")
			}
		}
	}
	switch mode {
	case "":
		return "absent"
	case "disable", "allow", "prefer":
		return "insecure_or_opportunistic"
	case "require":
		return "encrypted_without_identity_check"
	case "verify-ca", "verify-full":
		return "verified"
	}
	return "unrecognised"
}

func withSSLMode(dsn, mode string) string {
	if strings.Contains(dsn, "sslmode=") {
		// Replace the existing value rather than appending a second one.
		out := dsn
		i := strings.Index(out, "sslmode=")
		rest := out[i+len("sslmode="):]
		end := len(rest)
		if j := strings.IndexAny(rest, "& "); j >= 0 {
			end = j
		}
		return out[:i] + "sslmode=" + mode + rest[end:]
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		return dsn + sep + "sslmode=" + mode
	}
	return dsn + " sslmode=" + mode
}

// ConnectSimple dials the prevalidated target on ONE connection.
//
// The whole-run context is already running when this is called, so the connect
// bound is the smaller of the connect timeout and whatever remains of the run.
// Every later statement runs on this same proven connection: there is no pool,
// so no second session can inherit a proof made on the first.
func ConnectSimple(ctx context.Context, effectiveDSN string, cfg *SimpleBackfillConfig) (*pgx.Conn, error) {
	cc, err := pgx.ParseConfig(effectiveDSN)
	if err != nil {
		return nil, fmt.Errorf("%w: the effective DSN is unparseable", ErrTargetNotAllowlisted)
	}
	// Re-assert the single-target property on the configuration this function
	// is about to dial, so a divergence between prevalidation and connection
	// cannot open a fallback path (review finding SRT-01).
	if err := requireSingleAllowlistedTarget(cc, cfg); err != nil {
		return nil, err
	}
	if cc.TLSConfig != nil && cc.TLSConfig.InsecureSkipVerify {
		return nil, fmt.Errorf("%w: certificate verification is not active on the dial configuration",
			ErrTargetNotAllowlisted)
	}
	cc.ConnectTimeout = cfg.Limits.ConnectTimeout
	dialCtx, cancel := context.WithTimeout(ctx, cfg.Limits.ConnectTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(dialCtx, cc)
	if err != nil {
		return nil, sanitizedDBError(err)
	}
	return conn, nil
}

// NewLoopbackVenueClient builds a public client aimed at a LOOPBACK venue
// stub, so the built CLI can be exercised end to end with no external network.
//
// The loopback restriction is enforced inside: any non-loopback base is
// refused outright, so this cannot become a proxy or a redirect to a third
// party. The client type holds no credential of any kind, so there is nothing
// for a stub to capture either.
func NewLoopbackVenueClient(base string) (*PublicClient, error) {
	return newPublicClientForTestBase(base)
}

// NewLoopbackVenueClientAt is NewLoopbackVenueClient with the observation
// clock of a fixed-clock loopback run (R3-06). It is loopback-only by the same
// refusal; the production client has no way to set this clock.
func NewLoopbackVenueClientAt(base string, now func() time.Time) (*PublicClient, error) {
	c, err := newPublicClientForTestBase(base)
	if err != nil {
		return nil, err
	}
	c.observedClock = now
	return c, nil
}

// SimpleConnectBound reports the effective connect bound, for the report.
func SimpleConnectBound(ctx context.Context, cfg *SimpleBackfillConfig) time.Duration {
	bound := cfg.Limits.ConnectTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem < bound {
			bound = rem
		}
	}
	return bound
}
