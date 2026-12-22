// XAU counterpart of reviewer_independent_r3_test.go. Same compiled lifecycle
// assertions, with explicit simulation FX provenance and the XAU quantity.
package main

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestGuardXAUCompiledServeStopClosesExposureSafelyWithoutAI was named
// ...KeepsStoppedExposureProtected until the Owner's explicit §4
// clarification: /stop must "continue managing existing positions until
// safely closed" and "complete shutdown without requiring AI or agent
// intervention", so an active, protected position must not be held open
// indefinitely once stopped. Renamed and its post-/stop assertion updated
// accordingly; nothing before the /stop command in this test changed.
func TestGuardXAUCompiledServeStopClosesExposureSafelyWithoutAI(t *testing.T) {
	artifacts := filepath.Dir(buildCLI(t))
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	// switchedPolicy already supplies the Owner-simulated THB/USD rate
	// required for admission; this test no longer needs its own patch.
	policy := switchedPolicy(t, true, true, true)
	raw, err := os.ReadFile(policy)
	if err != nil {
		t.Fatal(err)
	}
	owner, channel := yamlValue(string(raw), "owner_user_id"), yamlValue(string(raw), "channel_id")
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(filepath.Join(artifacts, "qtrs-demo"), "serve", "-config", policy, "-loopback-deps", "nominal", "-interval", "1s", "-at", e2eAt, "-ready-file", ready)
	cmd.Env = append(os.Environ(), "BINANCE_DEMO_API_KEY=", "BINANCE_DEMO_SECRET_KEY=", "DATABASE_URL=", "TEST_DATABASE_URL=", "QTRS_DEMO_EXECUTION_ENABLED=", "QTRS_E2E_DISCORD_PUBLIC_KEY="+hex.EncodeToString(pub))
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	var addr string
	deadline := time.Now().Add(5 * time.Second)
	for addr == "" {
		if b, e := os.ReadFile(ready); e == nil {
			addr = strings.TrimSpace(string(b))
		}
		if time.Now().After(deadline) {
			t.Fatal("not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	at, _ := time.Parse(time.RFC3339, e2eAt)
	ts := fmt.Sprint(at.Unix())
	n := 0
	post := func(name string) string {
		n++
		body := fmt.Sprintf(`{"id":"independent-%d","application_id":"app-e2e","type":2,"guild_id":"guild-e2e","channel_id":%q,"member":{"user":{"id":%q}},"data":{"name":%q}}`, n, channel, owner, name)
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/interactions", strings.NewReader(body))
		sig := ed25519.Sign(priv, append([]byte(ts), body...))
		req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
		req.Header.Set("X-Signature-Timestamp", ts)
		resp, e := (&http.Client{Timeout: time.Second}).Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("%s HTTP=%d %s", name, resp.StatusCode, b)
		}
		return string(b)
	}
	if b := post("start"); !strings.Contains(b, "accepted") {
		t.Fatal(b)
	}
	deadline = time.Now().Add(4 * time.Second)
	var body string
	for {
		body = post("status")
		if strings.Contains(body, "filled=0.01400000") && strings.Contains(body, "protected=true") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("entry+protection not reached: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Log("compiled listener reached a filled and protected simulated position")
	if body = post("stop"); !strings.Contains(body, "accepted") {
		t.Fatal(body)
	}
	// Owner's §4 (explicit, authoritative over the earlier pause-only
	// reading): /stop must "continue managing existing positions until
	// safely closed" and "complete shutdown without requiring AI or agent
	// intervention" — holding the position open and protected forever is
	// NOT successful session completion. Poll until the exposure reaches a
	// genuine flat close, rather than asserting it stays open indefinitely.
	deadline = time.Now().Add(4 * time.Second)
	for {
		body = post("status")
		if strings.Contains(body, "state=STOPPED") && strings.Contains(body, "filled=0.00000000") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a /stop'd position was never safely closed out: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("after /stop, the exposure reached a safe deterministic close: %s", body)
	if !strings.Contains(body, "new_entry=false") {
		t.Fatal("/stop must still keep new-entry admission closed")
	}
	if err = cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-exited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown timeout")
	}
	if err = os.WriteFile(filepath.Join(artifacts, "compiled_serve_final.json"), []byte(stdout.String()), 0600); err != nil {
		t.Fatal(err)
	}
	var final struct {
		Cycles int      `json:"cycles"`
		Calls  []string `json:"venue_mutations"`
		Status struct {
			Filled    float64 `json:"filled_base_qty"`
			Protected bool    `json:"protection_covers_filled_qty"`
		} `json:"status"`
	}
	if err = json.Unmarshal([]byte(stdout.String()), &final); err != nil {
		t.Fatal(err)
	}
	if len(final.Calls) < 2 || final.Cycles < 2 || final.Status.Filled > 0 && !final.Status.Protected {
		t.Fatalf("bad final fixture lifecycle: %+v", final)
	}
	t.Logf("compiled cycles=%d calls=%v finalFilled=%v protected=%v", final.Cycles, final.Calls, final.Status.Filled, final.Status.Protected)
}
