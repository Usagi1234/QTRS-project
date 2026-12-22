package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/mvp"
)

func TestReadEnvAndMissingSettings(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(p, []byte("\ufeff# c\r\nBINANCE_DEMO_API_KEY=\"a=b\"\r\nexport DISCORD_PUBLIC_KEY='k'\r\n\r\n"), 0o600)
	env, err := readEnv(p)
	if err != nil || env["BINANCE_DEMO_API_KEY"] != "a=b" || env["DISCORD_PUBLIC_KEY"] != "k" {
		t.Fatal(env, err)
	}
	if err := checkEnv(env); err == nil || !strings.Contains(err.Error(), "NEON_DATABASE_URL") || strings.Contains(err.Error(), "a=b") {
		t.Fatal(err)
	}
	if required[5] != demo.ExecutionApprovalEnvVar {
		t.Fatal("the approval variable was renamed")
	}
}

func TestApplyFXKeepsATHBPolicyValid(t *testing.T) {
	text, err := os.ReadFile("../../configs/demo_mvp.session_xauusdt_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if fxLine.Match(text) {
		t.Fatal("the shipped policy is in USD, so the launcher must not look for a rate")
	}
	usd := regexp.MustCompile(`(?m)^    capital_usd: .*$`)
	if !usd.Match(text) {
		t.Fatal("capital_usd not found")
	}
	text = usd.ReplaceAll(text, []byte("    capital_thb: 1000.0\n    fx_rate_validity: 24h\n    fx_rate_thb_per_usd: 34.17\n"+
		"    fx_rate_observed_at_utc: 2026-12-22T12:18:22Z\n    fx_rate_source: \"test\""))
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	out, err := applyFX(text, 34.5, now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "s.yaml")
	_ = os.WriteFile(p, out, 0o600)
	c, err := mvp.LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if fx, ok := c.Risk.Capital.OwnerFX(); !ok || fx.RateTHBPerUSD != 34.5 || !fx.ObservedAtUTC.Equal(now) {
		t.Fatal(fx)
	}
	for _, bad := range []float64{0, 50} {
		if _, err := applyFX(text, bad, now, now); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
