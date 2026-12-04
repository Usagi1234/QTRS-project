package testdb

import (
	"net"
	"testing"
)

func TestProveMissingApprovalAndConfig(t *testing.T) {
	cases := []Config{
		{DatabaseURL: "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable", TestDatabaseURL: "", ApprovedIdentity: "127.0.0.1:5433/qtrs_test/qtrs"},
		{DatabaseURL: "", TestDatabaseURL: "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable", ApprovedIdentity: "127.0.0.1:5433/qtrs_test/qtrs"},
		{DatabaseURL: "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable", TestDatabaseURL: "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable", ApprovedIdentity: ""},
	}
	for i, cfg := range cases {
		if err := ProveNonMutating(cfg); err == nil {
			t.Fatalf("case %d: expected rejection", i)
		}
	}
}

func TestProveMalformedAmbiguousAndUnapproved(t *testing.T) {
	if err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "not-a-dsn",
		ApprovedIdentity: "127.0.0.1:5433/qtrs_test/qtrs",
	}); err == nil {
		t.Fatal("expected malformed rejection")
	}
	if err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable",
		ApprovedIdentity: "bad-identity",
	}); err == nil {
		t.Fatal("expected malformed approval rejection")
	}
	if err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/research_main?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5433/qtrs_test/qtrs",
	}); err == nil {
		t.Fatal("expected unapproved target rejection")
	}
}

func TestProveRenamedDevEquivalentAndProdRejected(t *testing.T) {
	if err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/my_renamed_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/my_renamed_dev?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5433/my_renamed_dev/qtrs",
	}); err == nil {
		t.Fatal("expected renamed-dev same-target rejection")
	}
	if err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@localhost:5433/analytics_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/analytics_dev?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5433/analytics_dev/qtrs",
	}); err == nil {
		t.Fatal("expected equivalent DSN rejection")
	}
	if err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_prod?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5433/qtrs_prod/qtrs",
	}); err == nil {
		t.Fatal("expected production-like rejection")
	}
}

func TestProveSharedTestSuffixIsNotAuthorization(t *testing.T) {
	err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_test?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_test?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5432/qtrs_test/qtrs",
	})
	if err == nil {
		t.Fatal("expected shared *_test same-target rejection")
	}
}

func TestProveReservedDatabaseNamesRejected(t *testing.T) {
	for _, name := range []string{"postgres", "template0", "template1", "POSTGRES"} {
		err := ProveNonMutating(Config{
			DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
			TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/" + name + "?sslmode=disable",
			ApprovedIdentity: "127.0.0.1:5433/" + name + "/qtrs",
		})
		if err == nil {
			t.Fatalf("expected reserved name rejection for %q", name)
		}
	}
}

func TestProveCopiedIdentityStillPassesNonMutatingFilter(t *testing.T) {
	// r2 vulnerability surface: matching env identity alone still clears the
	// non-mutating filter. Write authorization requires AuthorizeConnected.
	err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5433/qtrs_test/qtrs",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@localhost:5433/qtrs_test?sslmode=disable",
		ApprovedIdentity: "127.0.0.1:5433/qtrs_test/qtrs",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestIsReservedDatabaseName(t *testing.T) {
	if !IsReservedDatabaseName("postgres") || !IsReservedDatabaseName("template0") || !IsReservedDatabaseName("template1") {
		t.Fatal("expected reserved names")
	}
	if IsReservedDatabaseName("qtrs_test") {
		t.Fatal("qtrs_test must not be reserved by name alone")
	}
}

func TestParseDSNTargetRejectsFallbacksTLSAndUnix(t *testing.T) {
	if _, err := ParseDSNTarget("postgres://qtrs:qtrs@127.0.0.1:15432/qtrs_test_disposable?sslmode=prefer"); err == nil {
		t.Fatal("expected sslmode=prefer / fallback rejection")
	}
	if _, err := ParseDSNTarget("postgres://qtrs:qtrs@127.0.0.1:15432,127.0.0.1:15433/qtrs_test_disposable?sslmode=disable"); err == nil {
		t.Fatal("expected multi-host fallback rejection")
	}
	if _, err := ParseDSNTarget("postgres://qtrs:qtrs@/qtrs_test_disposable?host=/tmp&sslmode=disable"); err == nil {
		t.Fatal("expected unix-socket host rejection")
	}
	got, err := ParseDSNTarget("postgres://qtrs_test_runner:x@127.0.0.1:15432/qtrs_test_disposable?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != "127.0.0.1" || got.Port != "15432" || got.Database != "qtrs_test_disposable" || got.User != "qtrs_test_runner" {
		t.Fatalf("unexpected parse: %+v", got)
	}
}

func TestProveNonMutatingRejectsFallbackDSN(t *testing.T) {
	err := ProveNonMutating(Config{
		DatabaseURL:      "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL:  "postgres://qtrs:qtrs@127.0.0.1:15432/qtrs_test_disposable?sslmode=prefer",
		ApprovedIdentity: "127.0.0.1:15432/qtrs_test_disposable/qtrs_test_runner",
	})
	if err == nil {
		t.Fatal("expected fallback/prefer rejection")
	}
}

type fakeAddr struct {
	network string
	addr    string
}

func (f fakeAddr) Network() string { return f.network }
func (f fakeAddr) String() string  { return f.addr }

func TestAssertTCPRemoteAddrMatchAndReject(t *testing.T) {
	approved := Identity{Host: "127.0.0.1", Port: "15432", Database: "qtrs_test_disposable", User: "qtrs_test_runner"}
	ok := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 15432}
	if err := assertTCPRemoteAddr(ok, approved); err != nil {
		t.Fatalf("expected match: %v", err)
	}
	mismatch := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5433}
	if err := assertTCPRemoteAddr(mismatch, approved); err == nil {
		t.Fatal("expected endpoint mismatch rejection")
	}
	if err := assertTCPRemoteAddr(nil, approved); err == nil {
		t.Fatal("expected nil addr rejection")
	}
	if err := assertTCPRemoteAddr(fakeAddr{network: "unix", addr: "@"}, approved); err == nil {
		t.Fatal("expected non-TCP rejection")
	}
}
