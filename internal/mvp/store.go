package mvp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Recording ports and the in-memory implementation.
//
// This task writes NO cloud database and applies NO migration. The SQL in
// migrations/drafts/0005_demo_mvp_draft.sql is an ADDITIVE DRAFT: it is not
// applied anywhere by this code, and the repository interfaces below are what
// a future authorized activation would implement against it. It deliberately
// sits OUTSIDE migrations/sql/, because the migrator applies every .sql file
// in that directory.
//
// The failed Phase-4 backfill writer is deliberately NOT reused for this path:
// its contract was cancelled and its review findings remain open, so the Demo
// MVP records through its own interfaces.

// ErrRecorderUnavailable marks a recorder outage. It blocks NEW entries,
// because an intent must be durable first, and never blocks an exit.
var ErrRecorderUnavailable = errors.New("mvp: the recorder is unavailable")

// SessionRepository records control sessions.
type SessionRepository interface {
	OpenSession(ctx context.Context, sessionID string, startedUTC time.Time, policyVersion string) error
	CloseSession(ctx context.Context, sessionID string, endedUTC time.Time, flat bool, handover bool) error
}

// IntentRepository records entry intents durably, before any send.
type IntentRepository interface {
	CommitIntent(ctx context.Context, in Intent) error
	IntentExists(ctx context.Context, intentID string) (bool, error)
}

// OrderRepository records submissions and their acknowledged outcomes.
type OrderRepository interface {
	RecordSubmission(ctx context.Context, intentID, clientOrderID string, atUTC time.Time) error
	RecordAcknowledgement(ctx context.Context, clientOrderID string, ack OrderAck, atUTC time.Time) error
	RecordUnknownAcknowledgement(ctx context.Context, clientOrderID, reason string, atUTC time.Time) error
}

// ReconciliationRepository records what the exchange actually held.
type ReconciliationRepository interface {
	RecordReconciliation(ctx context.Context, sessionID string, r Reconciliation) error
}

// DecisionRepository records the AI proposals that produced a decision, so a
// decision is auditable without trusting a model's own account of it.
type DecisionRepository interface {
	RecordEntryDecision(ctx context.Context, sessionID string, s Snapshot, d EntryDecision) error
	RecordManageDecision(ctx context.Context, sessionID string, p ManageProposal) error
}

// AuditRepository records events after the fact.
type AuditRepository interface {
	RecordAudit(ctx context.Context, rec AuditRecord) error
}

// Store is the whole recording surface a future activation implements.
type Store interface {
	SessionRepository
	IntentRepository
	OrderRepository
	ReconciliationRepository
	DecisionRepository
	AuditRepository
}

// MemoryStore is an in-memory Store. It is the only implementation this task
// ships: nothing is written to any database by this code.
type MemoryStore struct {
	mu sync.Mutex

	Sessions          map[string]time.Time
	Intents           map[string]Intent
	Submissions       []string
	Acks              []OrderAck
	UnknownAcks       []string
	UnknownAckReasons []string
	Reconciliations   []Reconciliation
	EntryDecisions    []EntryDecision
	ManageDecisions   []ManageProposal
	Audits            []AuditRecord

	// FailIntentCommit, when set, is returned by CommitIntent. A test uses it
	// to inject a proven rejection or an ambiguous commit.
	FailIntentCommit error
	// IntentVisibleDespiteError makes the intent land even though
	// CommitIntent returns an error, which is exactly the ambiguous-commit
	// case: the write took effect and the acknowledgement was lost.
	IntentVisibleDespiteError bool
	// FailIntentExists, when set, makes the ambiguity unresolvable.
	FailIntentExists error
	// FailAudit, when set, is returned by RecordAudit.
	FailAudit error
	// FailResolveNotFoundFlat, when set, is returned by
	// RecordResolvedNotFoundFlat, so a test can prove a write failure blocks
	// the release instead of losing it silently (R7UE-01).
	FailResolveNotFoundFlat error
	// ResolvedNotFoundFlat records every identity settled this way, for a
	// test to assert on.
	ResolvedNotFoundFlat []string
}

// NewMemoryStore builds an empty in-memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		Sessions: map[string]time.Time{},
		Intents:  map[string]Intent{},
	}
}

// OpenSession records a session start.
func (m *MemoryStore) OpenSession(_ context.Context, sessionID string, startedUTC time.Time, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Sessions[sessionID] = startedUTC
	return nil
}

// CloseSession records a session end.
func (m *MemoryStore) CloseSession(_ context.Context, sessionID string, endedUTC time.Time, flat, handover bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Audits = append(m.Audits, AuditRecord{SessionID: sessionID, Kind: "SESSION_CLOSED",
		Detail: fmt.Sprintf("flat=%t handover=%t", flat, handover), AtUTC: endedUTC})
	return nil
}

// CommitIntent records an entry intent durably.
func (m *MemoryStore) CommitIntent(_ context.Context, in Intent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailIntentCommit != nil {
		if m.IntentVisibleDespiteError {
			m.Intents[in.IntentID] = in
		}
		return m.FailIntentCommit
	}
	m.Intents[in.IntentID] = in
	return nil
}

// IntentExists answers whether an intent is recorded.
func (m *MemoryStore) IntentExists(_ context.Context, intentID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailIntentExists != nil {
		return false, m.FailIntentExists
	}
	_, ok := m.Intents[intentID]
	return ok, nil
}

// RecordSubmission records that an order was sent.
func (m *MemoryStore) RecordSubmission(_ context.Context, intentID, clientOrderID string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Submissions = append(m.Submissions, intentID+"/"+clientOrderID)
	return nil
}

// RecordAcknowledgement records a venue acknowledgement.
func (m *MemoryStore) RecordAcknowledgement(_ context.Context, _ string, ack OrderAck, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Acks = append(m.Acks, ack)
	return nil
}

// RecordUnknownAcknowledgement records that an acknowledgement was lost,
// together with the already-classified reason, mirroring PGStore so the two
// implementations stay consistent.
func (m *MemoryStore) RecordUnknownAcknowledgement(_ context.Context, clientOrderID, reason string, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.UnknownAcks = append(m.UnknownAcks, clientOrderID)
	m.UnknownAckReasons = append(m.UnknownAckReasons, reason)
	return nil
}

// RecordResolvedNotFoundFlat records that an UNKNOWN-acknowledged entry was
// settled because the venue's lookup reported it absent while the account
// was flat (R7UE-01).
func (m *MemoryStore) RecordResolvedNotFoundFlat(_ context.Context, intentID, clientOrderID string,
	_ float64, _ int, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailResolveNotFoundFlat != nil {
		return m.FailResolveNotFoundFlat
	}
	// R7UE-01A: mirror PGStore's committed-pair check so the two
	// implementations stay behaviorally consistent. A real but mismatched
	// intentID/clientOrderID pair must fail closed, never record anything.
	committed, ok := m.Intents[intentID]
	if !ok || committed.ClientOrderID != clientOrderID {
		return fmt.Errorf("%w: no committed intent carries the identity %s/%s", ErrUnknownAck,
			intentID, clientOrderID)
	}
	m.ResolvedNotFoundFlat = append(m.ResolvedNotFoundFlat, intentID+"/"+clientOrderID)
	return nil
}

// RecordReconciliation records an exchange reconciliation.
func (m *MemoryStore) RecordReconciliation(_ context.Context, _ string, r Reconciliation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Reconciliations = append(m.Reconciliations, r)
	return nil
}

// RecordEntryDecision records an entry decision and its proposals.
func (m *MemoryStore) RecordEntryDecision(_ context.Context, _ string, _ Snapshot, d EntryDecision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.EntryDecisions = append(m.EntryDecisions, d)
	return nil
}

// RecordManageDecision records a management decision.
func (m *MemoryStore) RecordManageDecision(_ context.Context, _ string, p ManageProposal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ManageDecisions = append(m.ManageDecisions, p)
	return nil
}

// RecordAudit records an after-the-fact event.
func (m *MemoryStore) RecordAudit(_ context.Context, rec AuditRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.FailAudit != nil {
		return m.FailAudit
	}
	m.Audits = append(m.Audits, rec)
	return nil
}

// AuditKinds lists the recorded audit kinds in order, for assertions.
func (m *MemoryStore) AuditKinds() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.Audits))
	for _, a := range m.Audits {
		out = append(out, a.Kind)
	}
	return out
}

// IntentIDs lists recorded intent ids in sorted order.
func (m *MemoryStore) IntentIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.Intents))
	for id := range m.Intents {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

var _ Store = (*MemoryStore)(nil)
var _ Recorder = (*MemoryStore)(nil)

// Durable reports FALSE, always.
//
// MemoryStore keeps everything in this process's heap. A crash, a restart or a
// deploy loses every intent, decision and audit record it holds, which is
// exactly the state a durable recorder exists to survive. r1 described a nil
// return from a map write as a durable commit; this method exists so no status
// report, document or caller can make that claim again.
func (*MemoryStore) Durable() bool { return false }
