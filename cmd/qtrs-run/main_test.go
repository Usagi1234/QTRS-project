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

func TestResumeOnlyWhenItWasTrading(t *testing.T) {
	for _, c := range []struct {
		name, intent, state, used string
		want                      bool
	}{
		{"shut down while trading", "RUN", "EXIT", "p", true},
		{"power cut while trading", "RUN", "RUN", "p", true},
		{"cut off before the first write", "", "RUN", "p", true},
		{"stopped by the Owner or a limit", "IDLE", "IDLE", "p", false},
		{"stopped, then shut down", "IDLE", "EXIT", "p", false},
		{"ended by an older version", "", "EXIT", "p", false},
		{"the policy was changed", "RUN", "RUN", "other", false},
	} {
		runs := t.TempDir()
		for _, name := range []string{"20260101T000000Z", "20260102T000000Z"} {
			d := filepath.Join(runs, name)
			_ = os.Mkdir(d, 0o700)
			files := map[string]string{"session.yaml": c.used, "run_intent": c.intent, "run_state": c.state}
			if name == "20260101T000000Z" { // an older run must not decide
				files = map[string]string{"session.yaml": "p", "run_state": "RUN"}
				if c.want {
					files["run_state"] = "IDLE"
				}
			}
			for f, text := range files {
				if text != "" {
					_ = os.WriteFile(filepath.Join(d, f), []byte(text+"\n"), 0o600)
				}
			}
		}
		if got := wasTrading(runs, []byte("p\n")); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if wasTrading(filepath.Join(t.TempDir(), "none"), nil) {
		t.Error("no run yet, but it resumes")
	}
}
