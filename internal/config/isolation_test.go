package config

import "testing"

func TestProveRenamedDevelopmentDatabaseRejected(t *testing.T) {
	err := ProveTestDatabaseIsolation(
		"postgres://qtrs:qtrs@127.0.0.1:5433/my_renamed_dev?sslmode=disable",
		"postgres://qtrs:qtrs@127.0.0.1:5433/my_renamed_dev?sslmode=disable",
		"127.0.0.1:5433/my_renamed_dev/qtrs",
	)
	if err == nil {
		t.Fatal("expected renamed development target rejection")
	}
}

func TestProveEquivalentDSNSpellingRejected(t *testing.T) {
	err := ProveTestDatabaseIsolation(
		"postgres://qtrs:qtrs@localhost:5433/analytics_dev?sslmode=disable",
		"postgres://qtrs:qtrs@127.0.0.1:5433/analytics_dev?sslmode=disable",
		"127.0.0.1:5433/analytics_dev/qtrs",
	)
	if err == nil {
		t.Fatal("expected equivalent DSN rejection")
	}
}

func TestProveMissingAndMalformedRejected(t *testing.T) {
	if err := ProveTestDatabaseIsolation("postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable", "", "127.0.0.1:5433/qtrs_test/qtrs"); err == nil {
		t.Fatal("expected missing test DSN rejection")
	}
	if err := ProveTestDatabaseIsolation(
		"postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		"not-a-dsn",
		"127.0.0.1:5433/qtrs_test/qtrs",
	); err == nil {
		t.Fatal("expected malformed test DSN rejection")
	}
	if err := ProveTestDatabaseIsolation(
		"",
		"postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable",
		"127.0.0.1:5433/qtrs_test/qtrs",
	); err == nil {
		t.Fatal("expected missing DATABASE_URL rejection")
	}
}

func TestRejectSharedTestSuffixException(t *testing.T) {
	err := ProveTestDatabaseIsolation(
		"postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_test?sslmode=disable",
		"postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_test?sslmode=disable",
		"127.0.0.1:5432/qtrs_test/qtrs",
	)
	if err == nil {
		t.Fatal("expected shared *_test exception removal")
	}
}

func TestRejectLiteralQtrsDevStill(t *testing.T) {
	err := ProveTestDatabaseIsolation(
		"postgres://qtrs:qtrs@127.0.0.1:5433/other?sslmode=disable",
		"postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		"127.0.0.1:5433/qtrs_dev/qtrs",
	)
	if err == nil {
		t.Fatal("expected qtrs_dev rejection")
	}
}

func TestProveApprovedDisposableAccepted(t *testing.T) {
	err := ProveTestDatabaseIsolation(
		"postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		"postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable",
		"127.0.0.1:5433/qtrs_test/qtrs",
	)
	if err != nil {
		t.Fatal(err)
	}
}
