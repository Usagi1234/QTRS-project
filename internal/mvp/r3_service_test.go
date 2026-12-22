package mvp

// r3 tests for the R2-A service lifecycle with no external dependency.

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestR3ServiceStopsListenerThenLoop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var loopStopped atomic.Bool
	var served atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served.Add(1); w.WriteHeader(204) })
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- RunService(ctx, ServiceOptions{Handler: h, Listener: ln, ShutdownGrace: time.Second,
			OnReady: func(a string) { ready <- a },
			Loop:    func(c context.Context) error { <-c.Done(); loopStopped.Store(true); return c.Err() }})
	}()
	addr := <-ready
	resp, err := http.Post("http://"+addr+"/interactions", "application/json", strings.NewReader("{}"))
	if err != nil || resp.StatusCode != 204 {
		t.Fatalf("listener did not serve: %v", err)
	}
	resp.Body.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("clean shutdown returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunService did not return")
	}
	if !loopStopped.Load() {
		t.Fatal("the runtime loop was not stopped")
	}
	if _, err := http.Post("http://"+addr+"/interactions", "application/json", strings.NewReader("{}")); err == nil {
		t.Fatal("the listener still accepts after shutdown")
	}
}

func TestR3ServerIsBounded(t *testing.T) {
	s := NewInteractionServer(http.NotFoundHandler())
	if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= 0 || s.WriteTimeout <= 0 || s.IdleTimeout <= 0 || s.MaxHeaderBytes <= 0 {
		t.Fatalf("unbounded server: %+v", s)
	}
}

func TestR3CycleIntervalIsBoundedByProtection(t *testing.T) {
	cfg := loopbackConfig(t)
	limit := *cfg.Risk.FlattenPolicy.MaxUnprotectedDuration / 2
	if ValidateCycleInterval(cfg, limit) != nil || ValidateCycleInterval(cfg, limit+time.Second) == nil ||
		ValidateCycleInterval(cfg, 0) == nil {
		t.Fatal("the cycle interval bound is not enforced")
	}
}

func TestR3BindingsRefuseUnknownFieldsAndPublicListen(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "b"+time.Now().Format("150405.000000000")+".json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := `{"listen":"127.0.0.1:8080","cycle_interval":"30s","recording":{"host":"h.neon.tech","database":"d","role":"r","port":5432,"dsn_env":"QTRS_DSN"},"gpt":{"model":"g","key_env":"K1","max_usd_per_token":0.1},"claude":{"model":"c","key_env":"K2","max_usd_per_token":0.1}}`
	if _, _, err := LoadServiceBindings(write(good), true); err != nil {
		t.Fatalf("valid bindings refused: %v", err)
	}
	for name, body := range map[string]string{
		"inline secret": strings.Replace(good, `"dsn_env":"QTRS_DSN"`, `"dsn_env":"QTRS_DSN","dsn":"postgres://x"`, 1),
		"public listen": strings.Replace(good, "127.0.0.1:8080", "0.0.0.0:8080", 1),
		"bad env name":  strings.Replace(good, `"QTRS_DSN"`, `"postgres://u:p@h/d"`, 1),
	} {
		if _, _, err := LoadServiceBindings(write(body), true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
