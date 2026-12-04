package intel

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// reservedTestdbAdvisoryLockKey matches testdb.AdvisoryLockKey and must never be reused.
const reservedTestdbAdvisoryLockKey int64 = 0x5154525350320002

// ContentionError is a controlled, retryable serialization failure (maps to HTTP 503).
type ContentionError struct {
	Code    string
	Message string
}

func (e *ContentionError) Error() string {
	if e == nil {
		return "contention"
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// EventAdvisoryKey derives a transaction-scoped advisory lock key for one event_id.
// Namespace is distinct from the disposable-test database advisory lock.
func EventAdvisoryKey(eventID string) int64 {
	sum := sha256.Sum256([]byte("qtrs-intel-event-lock-v1:" + eventID))
	var v uint64
	for i := 0; i < 8; i++ {
		v = (v << 8) | uint64(sum[i])
	}
	v &= 0x7fffffffffffffff
	key := int64(v)
	if key == 0 || key == reservedTestdbAdvisoryLockKey {
		key ^= 0x5154525300050001
		if key < 0 {
			key = -key
		}
		if key == 0 || key == reservedTestdbAdvisoryLockKey {
			key = 0x5154525300050002
		}
	}
	return key
}

// UniqueSortedEventIDs returns de-duplicated event IDs in ascending order.
func UniqueSortedEventIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// LockEventIDs acquires transaction-scoped advisory locks for every event ID in sorted order.
// Callers must hold locks before any revision_no reads or writes for those events.
func LockEventIDs(ctx context.Context, tx pgx.Tx, eventIDs []string) error {
	for _, id := range UniqueSortedEventIDs(eventIDs) {
		key := EventAdvisoryKey(id)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, key); err != nil {
			return &ContentionError{
				Code:    "event_lock_contention",
				Message: fmt.Sprintf("unable to acquire event lock for %s", id),
			}
		}
	}
	return nil
}
