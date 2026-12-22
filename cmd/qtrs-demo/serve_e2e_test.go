package main

// r3 compiled-binary tests for R2-A: the production `serve` entrypoint refuses
// by default before any I/O, and the SAME service lifecycle serves signed
// interactions over a real loopback listener while the runtime loop runs, then
// shuts down in order on SIGTERM. Dependencies in the E2E are in-process
// (-loopback-deps); no Demo, provider, Discord or database call is made.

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

const e2eAt = "2026-12-12T09:00:00Z"

// switchedPolicy writes a copy of the example policy with the named switches
// on and the Discord scope filled in with test identities.
func switchedPolicy(t *testing.T, trading, providers, interactions bool) string {
	t.Helper()
	raw, err := os.ReadFile(examplePolicy)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	set := func(key string, on bool) {
		if on {
			s = strings.Replace(s, key+": false", key+": true", 1)
		}
	}
	set("trading_enabled", trading)
	set("providers_enabled", providers)
	set("interactions_enabled", interactions)
	s = strings.Replace(s, `guild_id: ""`, `guild_id: "guild-e2e"`, 1)
	s = strings.Replace(s, `application_id: ""`, `application_id: "app-e2e"`, 1)
	s = strings.Replace(s, `public_key_env: "DISCORD_PUBLIC_KEY"`, `public_key_env: "QTRS_E2E_DISCORD_PUBLIC_KEY"`, 1)
	// The example policy deliberately omits the Owner-supplied THB/USD rate
	// (demo_mvp.example.yaml:110-112), so admission fails closed without one.
	// The E2E fixture supplies one dated at e2eAt, well inside fx_rate_validity,
	// nested under risk.capital alongside capital_reserve_quote.
	s = strings.Replace(s, "capital_reserve_quote: 6.25",
		"capital_reserve_quote: 6.25\n"+
			"    fx_rate_thb_per_usd: 32.0\n"+
			"    fx_rate_observed_at_utc: "+e2eAt+"\n"+
			`    fx_rate_source: "e2e-fixture"`, 1)
	p := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeBindings(t *testing.T) string {
	t.Helper()
	b := `{"listen":"127.0.0.1:0","cycle_interval":"30s",
	 "recording":{"host":"ep-e2e.example.neon.tech","database":"qtrs","role":"qtrs_demo","port":5432,"dsn_env":"QTRS_E2E_DSN_UNSET"},
	 "gpt":{"model":"m-gpt","key_env":"QTRS_E2E_GPT_KEY_UNSET","max_usd_per_token":0.00001},
	 "claude":{"model":"m-claude","key_env":"QTRS_E2E_CLAUDE_KEY_UNSET","max_usd_per_token":0.00001}}`
	p := filepath.Join(t.TempDir(), "bindings.json")
	if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCLIServeIsDisabledByDefault(t *testing.T) {
	bin := buildCLI(t)
	bind := writeBindings(t)

	cases := []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{"no bindings", []string{"serve", "-config", examplePolicy}, nil, "-bindings is required"},
		{"shipped policy", []string{"serve", "-config", examplePolicy, "-bindings", bind, "-activate-demo"},
			[]string{"QTRS_DEMO_EXECUTION_ENABLED=I-AUTHORIZE-DEMO-ORDERS"}, "trading_enabled is false"},
		{"no operator approval", []string{"serve", "-config", switchedPolicy(t, true, true, true), "-bindings", bind, "-activate-demo"},
			[]string{"QTRS_DEMO_EXECUTION_ENABLED="}, "operator execution approval is absent"},
		{"interactions off", []string{"serve", "-config", switchedPolicy(t, true, true, false), "-bindings", bind, "-activate-demo"},
			nil, "interactions_enabled is false"},
		{"bad interval", []string{"serve", "-config", examplePolicy, "-loopback-deps", "nominal", "-interval", "5m"},
			nil, "cycle interval"},
		{"public listen", []string{"serve", "-config", examplePolicy, "-loopback-deps", "nominal", "-listen", "0.0.0.0:0"},
			nil, "not a loopback address"},
		{"mixed modes", []string{"serve", "-config", examplePolicy, "-loopback-deps", "nominal", "-activate-demo"},
			nil, "cannot be combined"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(bin, c.args...)
			cmd.Env = append(os.Environ(), "BINANCE_DEMO_API_KEY=", "BINANCE_DEMO_SECRET_KEY=",
				"DATABASE_URL=", "TEST_DATABASE_URL=", "QTRS_DEMO_EXECUTION_ENABLED=")
			cmd.Env = append(cmd.Env, c.env...)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			if err == nil {
				t.Fatal("serve exited 0")
			}
			if !strings.Contains(stderr.String(), c.want) {
				t.Fatalf("refusal %q does not say %q", stderr.String(), c.want)
			}
		})
	}
}

func TestCLIServeActivationIsRequiredEvenWithEverySwitchOn(t *testing.T) {
	bin := buildCLI(t)
	cmd := exec.Command(bin, "serve", "-config", switchedPolicy(t, true, true, true), "-bindings", writeBindings(t))
	cmd.Env = append(os.Environ(), "BINANCE_DEMO_API_KEY=", "BINANCE_DEMO_SECRET_KEY=", "DATABASE_URL=",
		"TEST_DATABASE_URL=", "QTRS_DEMO_EXECUTION_ENABLED=I-AUTHORIZE-DEMO-ORDERS")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if cmd.Run() == nil || !strings.Contains(stderr.String(), "-activate-demo was not given") {
		t.Fatalf("serve without -activate-demo was not refused: %s", stderr.String())
	}
}

func TestCLIServeLoopbackE2E(t *testing.T) {
	bin := buildCLI(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	policy := switchedPolicy(t, false, false, true)
	raw, _ := os.ReadFile(policy)
	owner, channel := yamlValue(string(raw), "owner_user_id"), yamlValue(string(raw), "channel_id")
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(bin, "serve", "-config", policy, "-loopback-deps", "nominal", "-listen", "127.0.0.1:0",
		"-interval", "1s", "-at", e2eAt, "-ready-file", ready)
	cmd.Env = append(os.Environ(), "BINANCE_DEMO_API_KEY=", "BINANCE_DEMO_SECRET_KEY=", "DATABASE_URL=",
		"TEST_DATABASE_URL=", "QTRS_DEMO_EXECUTION_ENABLED=", "QTRS_E2E_DISCORD_PUBLIC_KEY="+hex.EncodeToString(pub))
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() { _ = cmd.Process.Kill() }()

	var addr string
	deadline := time.Now().Add(10 * time.Second)
	for addr == "" {
		if b, err := os.ReadFile(ready); err == nil && strings.HasSuffix(string(b), "\n") {
			addr = strings.TrimSpace(string(b))
		}
		select {
		case err := <-exited:
			t.Fatalf("serve exited before ready: %v\n%s", err, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve never became ready: %s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	at, _ := time.Parse(time.RFC3339, e2eAt)
	ts := fmt.Sprintf("%d", at.Unix())
	post := func(id, name string, sign bool) (int, map[string]any, time.Duration) {
		body := fmt.Sprintf(`{"id":%q,"application_id":"app-e2e","type":2,"guild_id":"guild-e2e","channel_id":%q,`+
			`"member":{"user":{"id":%q}},"data":{"name":%q}}`, id, channel, owner, name)
		req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/interactions", strings.NewReader(body))
		sig := ed25519.Sign(priv, append([]byte(ts), body...))
		if !sign {
			sig[0] ^= 0xff
		}
		req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
		req.Header.Set("X-Signature-Timestamp", ts)
		start := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		b, _ := io.ReadAll(resp.Body)
		_ = json.Unmarshal(b, &out)
		return resp.StatusCode, out, time.Since(start)
	}
	if code, _, _ := post("e2e-forged", "status", false); code != http.StatusUnauthorized {
		t.Fatalf("a forged signature got %d", code)
	}
	for _, c := range []string{"status", "start", "stop", "status"} {
		code, out, d := post("e2e-"+c+fmt.Sprint(time.Now().UnixNano()), c, true)
		if code != http.StatusOK {
			t.Fatalf("/%s got HTTP %d", c, code)
		}
		if d > 2500*time.Millisecond {
			t.Fatalf("/%s took %v, beyond the Discord response window", c, d)
		}
		if out["type"] != float64(4) {
			t.Fatalf("/%s answer is not an immediate channel message: %v", c, out)
		}
	}
	if code, _, _ := post("x", "status", true); code != http.StatusOK {
		t.Fatalf("status got %d", code)
	}
	// A body beyond the listener bound is refused, not read without limit.
	big := strings.NewReader(strings.Repeat("x", 128<<10))
	if resp, err := http.Post("http://"+addr+"/interactions", "application/json", big); err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Fatal("an oversized body was accepted")
		}
	}
	if resp, err := http.Get("http://" + addr + "/other"); err == nil {
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("an unrouted path got %d", resp.StatusCode)
		}
	}
	time.Sleep(1500 * time.Millisecond) // at least one more runtime cycle
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("serve did not shut down cleanly: %v\n%s", err, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("serve did not stop after SIGTERM: %s", stderr.String())
	}
	var final struct {
		Cycles   int      `json:"cycles"`
		Accepted int      `json:"interactions_accepted"`
		Unverif  int      `json:"interactions_unverified"`
		Handled  []string `json:"handled_commands"`
		Calls    []string `json:"venue_mutations"`
		Status   struct {
			Control string `json:"control_state"`
		} `json:"status"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &final); err != nil {
		t.Fatalf("final state is not JSON: %v\n%s", err, stdout.String())
	}
	t.Logf("final: cycles=%d accepted=%d unverified=%d handled=%v control=%s mutations=%d",
		final.Cycles, final.Accepted, final.Unverif, final.Handled, final.Status.Control, len(final.Calls))
	// The loop must run AND be paced by the interval: r3 first shipped a
	// loopback whose fixture sleep returned at once, and the loop spun.
	if final.Cycles < 2 || final.Cycles > 12 {
		t.Fatalf("the runtime loop ran %d cycle(s) in a few seconds at a 1s interval", final.Cycles)
	}
	if final.Unverif < 1 || final.Accepted < 4 {
		t.Fatalf("receiver counters do not show the exchange: %+v", final)
	}
	if !strings.Contains(stderr.String(), "service: stopped") {
		t.Fatalf("the ordered shutdown was not logged: %s", stderr.String())
	}
}

func yamlValue(doc, key string) string {
	for _, line := range strings.Split(doc, "\n") {
		l := strings.TrimSpace(line)
		if strings.HasPrefix(l, key+":") {
			return strings.Trim(strings.TrimSpace(strings.TrimPrefix(l, key+":")), `"`)
		}
	}
	return ""
}
