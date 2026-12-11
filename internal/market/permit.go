package market

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ExecutionPermit is the ONLY thing that can authorize a bounded write to the
// Neon target, and it is deliberately not expressible in configuration.
//
// Review finding NMD-01: naming a Neon target and flipping a flag must never
// be enough. A permit therefore binds, in one object that the Owner decides:
//
//	the exact target fingerprint (host:port/database/role, no secret),
//	the exact UTC window,
//	the SHA-256 of the configuration file the run must use,
//	the SHA-256 of the approved migration that must already be applied,
//	the budgets, and
//	an explicit manual-invocation acknowledgement.
//
// A permit that does not match the live configuration, the live connection or
// the live window is refused. Nothing in this build creates a real permit:
// `qtrs-market bounded-backfill` can only consume one supplied at invocation,
// and the repository ships no permit file.
type ExecutionPermit struct {
	// Approval identifies the Owner decision that produced this permit.
	ApprovalID string `json:"approval_id"`
	// IssuedUTC and ExpiresUTC bound when the permit may be used at all.
	IssuedUTC  time.Time `json:"issued_utc"`
	ExpiresUTC time.Time `json:"expires_utc"`

	// RunID ties every transaction, batch and audit row to this permit.
	RunID string `json:"run_id"`

	// TargetFingerprint is host:port/database/role. It contains no password
	// and no DSN.
	TargetFingerprint string `json:"target_fingerprint"`
	// TargetClassAllowed names the single class this permit unlocks.
	TargetClassAllowed TargetClass `json:"target_class_allowed"`

	// WindowStartUTC and WindowEndExclusiveUTC are the approved interval.
	WindowStartUTC        time.Time `json:"window_start_utc"`
	WindowEndExclusiveUTC time.Time `json:"window_end_exclusive_utc"`

	// ConfigSHA256 pins the configuration file contents.
	ConfigSHA256 string `json:"config_sha256"`
	// MigrationSHA256 pins the schema the target must already carry.
	MigrationSHA256 string `json:"migration_sha256"`
	// MigrationVersion is the schema_migrations version that must be present.
	MigrationVersion string `json:"migration_version"`

	// Budget is the ceiling set the Owner approved.
	Budget Budget `json:"budget"`

	// Streams lists the streams this permit covers.
	Streams []StreamKind `json:"streams"`
	// PersistAggregates records whether derived rows are included, because
	// they change the row count materially (review finding NMD-03).
	PersistAggregates bool `json:"persist_aggregates"`

	// ManualInvocation must be true: a permit may not be used by a scheduler
	// or by any automated follow-on.
	ManualInvocation bool `json:"manual_invocation"`
	// ReplayAllowed permits the bounded re-read of the same interval.
	ReplayAllowed bool `json:"replay_allowed"`
}

var (
	// ErrNoPermit is returned when a write would proceed without a permit.
	ErrNoPermit = errors.New("market: bounded Neon write requires an execution permit")
	// ErrPermitInvalid is returned for a structurally unusable permit.
	ErrPermitInvalid = errors.New("market: execution permit is invalid")
	// ErrPermitMismatch is returned when a permit does not match the live
	// configuration, window, target or migration.
	ErrPermitMismatch = errors.New("market: execution permit does not match this run")
	// ErrPermitExpired is returned outside the permit validity interval.
	ErrPermitExpired = errors.New("market: execution permit is outside its validity window")
)

// LoadPermit reads a permit from a file. The file is data, never a secret
// store: a permit contains no DSN and no password.
func LoadPermit(path string) (*ExecutionPermit, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read permit", ErrPermitInvalid)
	}
	var p ExecutionPermit
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrPermitInvalid, err)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// Validate checks the permit's own consistency.
func (p *ExecutionPermit) Validate() error {
	if p == nil {
		return ErrNoPermit
	}
	if strings.TrimSpace(p.ApprovalID) == "" {
		return fmt.Errorf("%w: approval_id is required", ErrPermitInvalid)
	}
	if strings.TrimSpace(p.RunID) == "" {
		return fmt.Errorf("%w: run_id is required", ErrPermitInvalid)
	}
	if !p.ManualInvocation {
		return fmt.Errorf("%w: manual_invocation must be true; no scheduled or automatic use", ErrPermitInvalid)
	}
	if p.TargetClassAllowed != TargetNeonBounded {
		return fmt.Errorf("%w: target_class_allowed must be %q", ErrPermitInvalid, TargetNeonBounded)
	}
	if _, err := ParseTargetFingerprint(p.TargetFingerprint); err != nil {
		return fmt.Errorf("%w: %v", ErrPermitInvalid, err)
	}
	if len(p.ConfigSHA256) != 64 || len(p.MigrationSHA256) != 64 {
		return fmt.Errorf("%w: config_sha256 and migration_sha256 must be full SHA-256 hex", ErrPermitInvalid)
	}
	if strings.TrimSpace(p.MigrationVersion) == "" {
		return fmt.Errorf("%w: migration_version is required", ErrPermitInvalid)
	}
	if p.IssuedUTC.IsZero() || p.ExpiresUTC.IsZero() || !p.ExpiresUTC.After(p.IssuedUTC) {
		return fmt.Errorf("%w: issued/expires must be a valid interval", ErrPermitInvalid)
	}
	if len(p.Streams) == 0 {
		return fmt.Errorf("%w: at least one stream must be named", ErrPermitInvalid)
	}
	for _, s := range p.Streams {
		switch s {
		case StreamTradeCandles, StreamMarkCandles, StreamFunding, StreamOpenInterest:
		default:
			return fmt.Errorf("%w: unknown stream %q", ErrPermitInvalid, s)
		}
	}
	if err := p.Budget.Validate(); err != nil {
		return err
	}
	w := p.Window()
	if !w.EndExclusive.After(w.Start) {
		return fmt.Errorf("%w: window is empty", ErrPermitInvalid)
	}
	if w.Duration() > MaxSmallBackfillWindow {
		return fmt.Errorf("%w: window %s exceeds the approved maximum of one complete UTC day",
			ErrPermitInvalid, w.Duration())
	}
	return nil
}

// Window returns the permit's approved interval.
func (p *ExecutionPermit) Window() FixedWindow {
	return FixedWindow{Start: p.WindowStartUTC.UTC(), EndExclusive: p.WindowEndExclusiveUTC.UTC()}
}

// BatchIDSeparator delimits the run identity from the rest of a batch id, so
// run binding is an EXACT field comparison rather than a prefix match (review
// finding BR-03: a foreign run sharing a prefix was accepted).
const BatchIDSeparator = "|"

// BatchIDFor builds a batch identifier whose first field is exactly the run id.
func BatchIDFor(runID, kind, timeframe string, fromUnix int64, replay bool) string {
	suffix := ""
	if replay {
		suffix = BatchIDSeparator + "replay"
	}
	return runID + BatchIDSeparator + kind + BatchIDSeparator + timeframe +
		BatchIDSeparator + fmt.Sprint(fromUnix) + suffix
}

// RunIDOfBatch extracts the run identity field of a batch id.
func RunIDOfBatch(batchID string) string {
	if i := strings.Index(batchID, BatchIDSeparator); i >= 0 {
		return batchID[:i]
	}
	return batchID
}

// CoversStream reports whether the permit includes a stream.
func (p *ExecutionPermit) CoversStream(s StreamKind) bool {
	for _, have := range p.Streams {
		if have == s {
			return true
		}
	}
	return false
}

// Authorize checks the permit against the live run inputs. Every mismatch is
// a refusal; nothing is adjusted to fit.
func (p *ExecutionPermit) Authorize(now time.Time, configSHA string, window FixedWindow, fingerprint string) error {
	if err := p.Validate(); err != nil {
		return err
	}
	t := now.UTC()
	if t.Before(p.IssuedUTC.UTC()) || !t.Before(p.ExpiresUTC.UTC()) {
		return fmt.Errorf("%w: now=%s valid=[%s,%s)", ErrPermitExpired,
			t.Format(time.RFC3339), p.IssuedUTC.UTC().Format(time.RFC3339),
			p.ExpiresUTC.UTC().Format(time.RFC3339))
	}
	if !strings.EqualFold(p.ConfigSHA256, configSHA) {
		return fmt.Errorf("%w: configuration hash differs from the approved one", ErrPermitMismatch)
	}
	pw := p.Window()
	if !pw.Start.Equal(window.Start) || !pw.EndExclusive.Equal(window.EndExclusive) {
		return fmt.Errorf("%w: requested window %s is not the approved %s", ErrPermitMismatch, window, pw)
	}
	if !strings.EqualFold(strings.TrimSpace(p.TargetFingerprint), strings.TrimSpace(fingerprint)) {
		return fmt.Errorf("%w: target fingerprint differs from the approved one", ErrPermitMismatch)
	}
	return nil
}

// TargetFingerprintOf renders host:port/database/role. It is used for permit
// comparison and for reports, and it never contains a password or a DSN.
func TargetFingerprintOf(host string, port uint16, database, role string) string {
	return fmt.Sprintf("%s:%d/%s/%s", strings.ToLower(strings.TrimSpace(host)), port,
		strings.TrimSpace(database), strings.TrimSpace(role))
}

// ParseTargetFingerprint validates the fingerprint shape.
func ParseTargetFingerprint(s string) (host string, err error) {
	trimmed := strings.TrimSpace(s)
	slash := strings.IndexByte(trimmed, '/')
	if slash <= 0 {
		return "", fmt.Errorf("target fingerprint must be host:port/database/role")
	}
	hostPort := trimmed[:slash]
	rest := trimmed[slash+1:]
	db, role, ok := strings.Cut(rest, "/")
	if !ok || strings.TrimSpace(db) == "" || strings.TrimSpace(role) == "" {
		return "", fmt.Errorf("target fingerprint must be host:port/database/role")
	}
	colon := strings.LastIndexByte(hostPort, ':')
	if colon <= 0 || colon == len(hostPort)-1 {
		return "", fmt.Errorf("target fingerprint must be host:port/database/role")
	}
	return hostPort[:colon], nil
}

// FileSHA256 returns the hex SHA-256 of a file, used to pin a configuration.
func FileSHA256(path string) (string, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
