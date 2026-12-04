package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDeliverReplayPostsExactSpoolBytes(t *testing.T) {
	payload := []byte(`{"schema_version":"openbot_intel_report.v1","report_id":"01REPLAY000000000000000001","status":"OK","items":[]}`)
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	var posts atomic.Int64
	var gotSHA string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		body, _ := io.ReadAll(r.Body)
		gotBody = body
		h := sha256.Sum256(body)
		gotSHA = hex.EncodeToString(h[:])
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"accepted","report_id":"01REPLAY000000000000000001","raw_report_id":1,"idempotent":false}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	if _, err := spool.Stage("01REPLAY000000000000000001", payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{Cfg: DeliveryConfig{BaseURL: srv.URL, Token: "t", HTTPClient: srv.Client(), MaxAttempts: 1}}
	out, err := client.DeliverWithRetry(context.Background(), spool, "01REPLAY000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != "accepted" {
		t.Fatalf("kind=%s", out.Kind)
	}
	if posts.Load() != 1 {
		t.Fatalf("posts=%d", posts.Load())
	}
	if gotSHA != wantSHA || string(gotBody) != string(payload) {
		t.Fatalf("body sha mismatch got=%s want=%s", gotSHA, wantSHA)
	}
	out2, err := client.DeliverWithRetry(context.Background(), spool, "01REPLAY000000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if out2.Kind != "accepted" || posts.Load() != 1 {
		t.Fatalf("accepted re-POST: kind=%s posts=%d", out2.Kind, posts.Load())
	}
}

func TestDeliverReplayTerminalAuth(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	payload := []byte(`{"report_id":"01REPLAY000000000000000002"}`)
	if _, err := spool.Stage("01REPLAY000000000000000002", payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{Cfg: DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 3}}
	out, err := client.DeliverWithRetry(context.Background(), spool, "01REPLAY000000000000000002")
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != "rejected" {
		t.Fatalf("kind=%s", out.Kind)
	}
	rec, _ := spool.Load("01REPLAY000000000000000002")
	if rec.State != SpoolRejected {
		t.Fatalf("state=%s", rec.State)
	}
	if posts.Load() != 1 {
		t.Fatalf("auth should be terminal after one attempt, posts=%d", posts.Load())
	}
	if _, err := client.DeliverWithRetry(context.Background(), spool, "01REPLAY000000000000000002"); err == nil {
		t.Fatal("rejected must refuse re-POST")
	}
}

func TestDeliverReplay5xxThenSuccess(t *testing.T) {
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := posts.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"accepted","report_id":"01REPLAY000000000000000003","raw_report_id":3}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	payload := []byte(`{"report_id":"01REPLAY000000000000000003"}`)
	if _, err := spool.Stage("01REPLAY000000000000000003", payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{Cfg: DeliveryConfig{
		BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 3,
		BackoffStart: time.Millisecond, BackoffCap: 2 * time.Millisecond,
	}}
	out, err := client.DeliverWithRetry(context.Background(), spool, "01REPLAY000000000000000003")
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != "accepted" {
		t.Fatalf("kind=%s", out.Kind)
	}
	if posts.Load() < 2 {
		t.Fatalf("expected retry after 5xx, posts=%d", posts.Load())
	}
	rec, _ := spool.Load("01REPLAY000000000000000003")
	if rec.State != SpoolAccepted {
		t.Fatalf("state=%s", rec.State)
	}
}

func TestDeliverConcurrentOnePostOneBusy(t *testing.T) {
	var posts atomic.Int64
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"accepted","report_id":"01REPLAY000000000000000004","raw_report_id":4}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	id := "01REPLAY000000000000000004"
	payload := []byte(`{"report_id":"01REPLAY000000000000000004"}`)
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{Cfg: DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 1}}

	var wg sync.WaitGroup
	type res struct {
		out Outcome
		err error
	}
	ch := make(chan res, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, err := client.DeliverWithRetry(context.Background(), spool, id)
		ch <- res{out, err}
	}()
	<-entered // first holder has POST in flight / acquired
	wg.Add(1)
	go func() {
		defer wg.Done()
		out, err := client.DeliverWithRetry(context.Background(), spool, id)
		ch <- res{out, err}
	}()
	// Give contender time to hit busy before releasing first POST.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	close(ch)

	var acceptedN, busyN int
	for r := range ch {
		switch {
		case r.out.Kind == "accepted" && r.err == nil:
			acceptedN++
		case errors.Is(r.err, ErrSpoolBusy) || r.out.Kind == "busy":
			busyN++
		default:
			t.Fatalf("unexpected result kind=%s err=%v", r.out.Kind, r.err)
		}
	}
	if posts.Load() != 1 {
		t.Fatalf("expected exactly one POST, got %d", posts.Load())
	}
	if acceptedN != 1 || busyN != 1 {
		t.Fatalf("want 1 accepted + 1 busy, got accepted=%d busy=%d", acceptedN, busyN)
	}
	// After accepted, replay must not POST again.
	out, err := client.DeliverWithRetry(context.Background(), spool, id)
	if err != nil || out.Kind != "accepted" {
		t.Fatalf("replay accepted: %v %v", out, err)
	}
	if posts.Load() != 1 {
		t.Fatalf("accepted replay must not POST, posts=%d", posts.Load())
	}
}
