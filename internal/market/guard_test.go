package market

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests are pure unit tests: they open no connection and need no
// clearance, so write-guard and scope-rejection coverage is executed on every
// run, outside the gated integration tests.

func mustPoolConfig(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse pool config: %v", err)
	}
	// NewWithConfig does not dial until a query is issued, so this builds a
	// pool object whose configuration can be classified without a database.
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("build pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestStoreDerivesTargetClassFromItsOwnPool(t *testing.T) {
	cases := []struct {
		name     string
		dsn      string
		approved string
		want     TargetClass
	}{
		{"neon direct", "postgres://u:pw@ep-demo-12345678.us-east-2.aws.neon.tech/qtrs?sslmode=verify-full", "", TargetNeonCloud},
		{"neon pooler", "postgres://u:pw@ep-demo-12345678-pooler.us-east-2.aws.neon.tech/qtrs?sslmode=require", "", TargetNeonCloud},
		{"local dev", "postgres://qtrs:pw@127.0.0.1:5433/qtrs_dev?sslmode=disable", "", TargetLocalDev},
		{"local but not approved", "postgres://qtrs:pw@127.0.0.1:5433/qtrs_test?sslmode=disable", "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner", TargetLocalDev},
		{"unrelated remote", "postgres://u:pw@db.example.com:5432/x?sslmode=disable", "", TargetUnknown},
		{"remote with tls", "postgres://u:pw@db.example.com:5432/x?sslmode=require", "", TargetUnknown},
		{"approved disposable", "postgres://qtrs_test_runner:pw@127.0.0.1:5433/qtrs_test_disposable?sslmode=disable", "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner", TargetApprovedDisposableTest},
		{"approved identity written as localhost", "postgres://qtrs_test_runner:pw@localhost:5433/qtrs_test_disposable?sslmode=disable", "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner", TargetApprovedDisposableTest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewStore(mustPoolConfig(t, tc.dsn), StoreOptions{ApprovedIdentity: tc.approved})
			if s.TargetClass() != tc.want {
				t.Fatalf("class = %q, want %q", s.TargetClass(), tc.want)
			}
		})
	}
}

func TestStoreIgnoresCallerClaimsAndRefusesNeonAndDev(t *testing.T) {
	ctx := context.Background()

	// A caller that WANTS to write to Neon, with the flag on and the approved
	// disposable identity supplied, is still refused: the class comes from the
	// pool, so "lying" about the target is not expressible.
	neon := NewStore(
		mustPoolConfig(t, "postgres://u:pw@ep-demo-12345678.us-east-2.aws.neon.tech/qtrs?sslmode=verify-full"),
		StoreOptions{WritesEnabled: true, ApprovedIdentity: "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner"},
	)
	if err := neon.WritesAuthorized(ctx); !errors.Is(err, ErrNeonWritesNotAuthorized) {
		t.Fatalf("Neon writes must be refused even when enabled and mislabelled, got %v", err)
	}

	dev := NewStore(
		mustPoolConfig(t, "postgres://qtrs:pw@127.0.0.1:5433/qtrs_dev?sslmode=disable"),
		StoreOptions{WritesEnabled: true, ApprovedIdentity: "127.0.0.1:5433/qtrs_dev/qtrs"},
	)
	// Even if the approved identity string names the dev database, the class is
	// approved_disposable_test only when it matches; here it matches, so the
	// database-side marker check is what must refuse it. Either way the result
	// must be a refusal, never a silent authorization.
	if err := dev.WritesAuthorized(ctx); err == nil {
		t.Fatal("a development database must never be authorized at this stage")
	}

	unknown := NewStore(
		mustPoolConfig(t, "postgres://u:pw@db.example.com:5432/x?sslmode=disable"),
		StoreOptions{WritesEnabled: true},
	)
	if err := unknown.WritesAuthorized(ctx); !errors.Is(err, ErrUnknownTargetNotAuthorized) {
		t.Fatalf("unclassified target must fail closed, got %v", err)
	}
}

func TestStoreWithoutWritesEnabledRefusesEvenOnApprovedTarget(t *testing.T) {
	s := NewStore(
		mustPoolConfig(t, "postgres://qtrs_test_runner:pw@127.0.0.1:5433/qtrs_test_disposable?sslmode=disable"),
		StoreOptions{ApprovedIdentity: "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner"},
	)
	if s.TargetClass() != TargetApprovedDisposableTest {
		t.Fatalf("class = %q", s.TargetClass())
	}
	if err := s.WritesAuthorized(context.Background()); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("writes must stay off until explicitly enabled, got %v", err)
	}
}

func TestStoreWithEmptyApprovedIdentityCannotAuthorize(t *testing.T) {
	s := NewStore(
		mustPoolConfig(t, "postgres://qtrs_test_runner:pw@127.0.0.1:5433/qtrs_test_disposable?sslmode=disable"),
		StoreOptions{WritesEnabled: true, ApprovedIdentity: "   "},
	)
	// Without a recorded clearance the pool classifies as local dev, which is
	// refused. An empty clearance can never become authorization.
	if err := s.WritesAuthorized(context.Background()); err == nil {
		t.Fatal("an empty approved identity must not authorize writes")
	}
}

func TestStoreWithNilPoolFailsClosed(t *testing.T) {
	s := NewStore(nil, StoreOptions{WritesEnabled: true,
		ApprovedIdentity: "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner"})
	if s.TargetClass() != TargetUnknown {
		t.Fatalf("a nil pool must classify as unknown, got %q", s.TargetClass())
	}
	if err := s.WritesAuthorized(context.Background()); !errors.Is(err, ErrUnknownTargetNotAuthorized) {
		t.Fatalf("nil pool must fail closed, got %v", err)
	}
}

func TestStoreRejectsMultiHostAndSocketTargets(t *testing.T) {
	for _, dsn := range []string{
		"postgres://qtrs_test_runner:pw@127.0.0.1:5433,127.0.0.1:5434/qtrs_test_disposable?sslmode=disable",
		"postgres://qtrs_test_runner:pw@/qtrs_test_disposable?host=/tmp&sslmode=disable",
	} {
		s := NewStore(mustPoolConfig(t, dsn), StoreOptions{
			WritesEnabled:    true,
			ApprovedIdentity: "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner",
		})
		if s.TargetClass() != TargetUnknown {
			t.Fatalf("dsn %q classified as %q, want unknown", dsn, s.TargetClass())
		}
		if err := s.WritesAuthorized(context.Background()); !errors.Is(err, ErrUnknownTargetNotAuthorized) {
			t.Fatalf("multi-host/socket target must fail closed, got %v", err)
		}
	}
}

func TestClassifyTargetMatchesPoolClassification(t *testing.T) {
	const approved = "127.0.0.1:5433/qtrs_test_disposable/qtrs_test_runner"
	for _, dsn := range []string{
		"postgres://u:pw@ep-demo-12345678.us-east-2.aws.neon.tech/qtrs?sslmode=verify-full",
		"postgres://qtrs:pw@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		"postgres://qtrs_test_runner:pw@127.0.0.1:5433/qtrs_test_disposable?sslmode=disable",
		"postgres://u:pw@db.example.com:5432/x?sslmode=disable",
	} {
		fromDSN, err := ClassifyTarget(dsn, approved)
		if err != nil {
			t.Fatalf("classify %q: %v", dsn, err)
		}
		fromPool := NewStore(mustPoolConfig(t, dsn), StoreOptions{ApprovedIdentity: approved}).TargetClass()
		if fromDSN != fromPool {
			t.Fatalf("dsn %q: preflight says %q but the pool says %q", dsn, fromDSN, fromPool)
		}
	}
}

func TestDisabledSinkRefusesEveryWrite(t *testing.T) {
	ctx := context.Background()
	var sink BatchSink = disabledSink{}
	if err := sink.WritesAuthorized(ctx); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("WritesAuthorized = %v", err)
	}
	if _, err := sink.ApplyTradeBatch(ctx, Batch{}, nil, nil, nil); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("ApplyTradeBatch = %v", err)
	}
	if _, err := sink.ApplyMarkBatch(ctx, Batch{}, nil, nil, nil); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("ApplyMarkBatch = %v", err)
	}
	if _, err := sink.ApplyFundingBatch(ctx, Batch{}, nil, nil); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("ApplyFundingBatch = %v", err)
	}
	if _, err := sink.ApplyOpenInterestBatch(ctx, Batch{}, nil, nil, nil, nil); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("ApplyOpenInterestBatch = %v", err)
	}
	if _, err := sink.Watermarks(ctx, SeriesIdentity{}, StreamTradeCandles); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("Watermarks = %v", err)
	}
}

func TestWatermarkLockKeysAreDistinctAndNotTheIsolationKey(t *testing.T) {
	seen := map[int64]string{}
	for _, stream := range []StreamKind{StreamTradeCandles, StreamMarkCandles, StreamFunding, StreamOpenInterest} {
		for _, id := range []int64{1, 2, 7, 1 << 20} {
			k := watermarkLockKey(id, stream)
			label := string(stream) + "/" + strings.TrimSpace(string(rune('0'+id%10)))
			if prev, dup := seen[k]; dup {
				t.Fatalf("lock key collision between %s and %s", prev, label)
			}
			seen[k] = label
			// 0x5154525350320002 is the testdb isolation advisory lock; the
			// market keys must live in a different numeric space.
			if k == 0x5154525350320002 {
				t.Fatal("market lock key collides with the isolation guard lock")
			}
		}
	}
}
