package delivery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testDeliveryGate(t *testing.T, spoolDir, reportID string, payload []byte) GateOpts {
	t.Helper()
	permits, want, sessions, probe := boundGatePermit(t, spoolDir, reportID, payload)
	return GateOpts{
		Permits:           permits,
		RequirePermit:     true,
		RequirePayloadSHA: true,
		PermitWant:        want,
		Sessions:          sessions,
		LifecycleProbe:    probe,
	}
}

type mutateOnLifecycleRead struct {
	base   LifecycleProbe
	reads  atomic.Int64
	onRead func(int64)
}

func (p *mutateOnLifecycleRead) ReadIdentity(ctx context.Context) (*ProcessIdentity, error) {
	n := p.reads.Add(1)
	if p.onRead != nil {
		p.onRead(n)
	}
	return p.base.ReadIdentity(ctx)
}

func TestDeliverReplayPostsExactSpoolBytes(t *testing.T) {
	payload := []byte(`{"schema_version":"openbot_intel_report.v1","report_id":"01REPLAY000000000000000001","status":"NO_NEW_DATA","items":[]}`)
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
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, Token: "t", HTTPClient: srv.Client(), MaxAttempts: 1},
		Gate: testDeliveryGate(t, dir, "01REPLAY000000000000000001", payload),
	}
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
	payload := []byte(`{"report_id":"01REPLAY000000000000000002","status":"NO_NEW_DATA","items":[]}`)
	if _, err := spool.Stage("01REPLAY000000000000000002", payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 3},
		Gate: testDeliveryGate(t, dir, "01REPLAY000000000000000002", payload),
	}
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
	payload := []byte(`{"report_id":"01REPLAY000000000000000003","status":"NO_NEW_DATA","items":[]}`)
	if _, err := spool.Stage("01REPLAY000000000000000003", payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{Cfg: DeliveryConfig{
		BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 3,
		BackoffStart: time.Millisecond, BackoffCap: 2 * time.Millisecond,
	}, Gate: testDeliveryGate(t, dir, "01REPLAY000000000000000003", payload)}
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
	payload := []byte(`{"report_id":"01REPLAY000000000000000004","status":"NO_NEW_DATA","items":[]}`)
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 1},
		Gate: testDeliveryGate(t, dir, id, payload),
	}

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

func TestDeliverAmbiguousHTTPKeepsTerminalAmbiguous(t *testing.T) {
	id := "01REPLAY000000000000000005"
	payload := []byte(`{"report_id":"01REPLAY000000000000000005","status":"NO_NEW_DATA","items":[]}`)
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`not-an-ack`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 3},
		Gate: testDeliveryGate(t, dir, id, payload),
	}
	out, err := client.DeliverWithRetry(context.Background(), spool, id)
	if err != nil {
		t.Fatal(err)
	}
	if out.Kind != "ambiguous" || posts.Load() != 1 {
		t.Fatalf("kind=%s posts=%d", out.Kind, posts.Load())
	}
	rec, err := spool.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != SpoolAmbiguous {
		t.Fatalf("state=%s", rec.State)
	}
	if _, err := client.DeliverWithRetry(context.Background(), spool, id); !errors.Is(err, ErrSpoolTerminal) {
		t.Fatalf("ambiguous replay must be terminal: %v", err)
	}
}

func TestDeliverRetryUsesLoweredSessionMaxItems(t *testing.T) {
	id := "01REPLAY000000000000000006"
	payload := []byte(`{"report_id":"01REPLAY000000000000000006","status":"OK","items":[{"event_id":"e1"},{"event_id":"e2"}]}`)
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	gate := testDeliveryGate(t, dir, id, payload)
	if err := gate.Sessions.withLock(func() error {
		rec, err := gate.Sessions.loadUnlocked()
		if err != nil {
			return err
		}
		rec.MaxItems = 1
		return gate.Sessions.writeAtomic(rec)
	}); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 1},
		Gate: gate,
	}
	if _, err := client.DeliverWithRetry(context.Background(), spool, id); !errors.Is(err, ErrPreingestRefuse) {
		t.Fatalf("lowered session cap=%v", err)
	}
	if posts.Load() != 0 {
		t.Fatalf("lowered cap posted %d times", posts.Load())
	}
}

func TestDeliverLegacyPendingWithoutPermitRefusesWithoutMutation(t *testing.T) {
	id := "legacy-pending-no-permit"
	payload := []byte("{\n  \"report_id\":\"legacy-pending-no-permit\",\n  \"status\":\"NO_NEW_DATA\",\n  \"items\":[]\n}\n")
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	gate := testDeliveryGate(t, dir, id, payload)
	if err := os.Remove(gate.Permits.pathFor(id)); err != nil {
		t.Fatal(err)
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 1},
		Gate: gate,
	}
	if _, err := client.DeliverWithRetry(context.Background(), spool, id); err == nil {
		t.Fatal("legacy pending record without permit must refuse")
	}
	if posts.Load() != 0 {
		t.Fatalf("missing permit posted %d times", posts.Load())
	}
	rec, err := spool.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != SpoolPending || rec.Attempts != 0 {
		t.Fatalf("record mutated on refusal: state=%s attempts=%d", rec.State, rec.Attempts)
	}
	if !bytesEqual(rec.Payload, payload) {
		t.Fatalf("payload bytes changed: got=%q want=%q", rec.Payload, payload)
	}
}

func TestDeliverWrongVerdictRestoresPendingThenCorrectVerdictPosts(t *testing.T) {
	id := "wrong-then-correct-verdict"
	payload := []byte(`{"report_id":"wrong-then-correct-verdict","status":"OK","items":[{"event_id":"e1"}]}`)
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"accepted","report_id":"wrong-then-correct-verdict","raw_report_id":1}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	gate := testDeliveryGate(t, dir, id, payload)
	verdictPath := filepath.Join(dir, "verdict.json")
	correct := []byte(`{"report_id":"wrong-then-correct-verdict","status":"OK","items":[{"event_id":"e1","verification_status":"VERIFIED"}]}`)
	wrong := []byte(`{"report_id":"other","status":"OK","items":[{"event_id":"e1","verification_status":"VERIFIED"}]}`)
	if err := os.WriteFile(verdictPath, correct, 0o600); err != nil {
		t.Fatal(err)
	}
	gate.VerdictPath = verdictPath
	gate.VerdictSHA256 = bytesSHA256(correct)
	var mutationErr error
	gate.LifecycleProbe = &mutateOnLifecycleRead{
		base: gate.LifecycleProbe,
		onRead: func(n int64) {
			// First read is preflight. Swap only after Acquire, during the
			// second live validation, to exercise in_flight -> pending restore.
			if n == 2 {
				mutationErr = os.WriteFile(verdictPath, wrong, 0o600)
			}
		},
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 1},
		Gate: gate,
	}

	if _, err := client.DeliverWithRetry(context.Background(), spool, id); !errors.Is(err, ErrPreingestRefuse) {
		t.Fatalf("wrong verdict error=%v", err)
	}
	if mutationErr != nil {
		t.Fatal(mutationErr)
	}
	if posts.Load() != 0 {
		t.Fatalf("wrong verdict posted %d times", posts.Load())
	}
	refused, err := spool.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if refused.State != SpoolPending || refused.Attempts != 1 || !bytesEqual(refused.Payload, payload) {
		t.Fatalf("refusal did not restore pending payload: state=%s attempts=%d payload=%q", refused.State, refused.Attempts, refused.Payload)
	}

	if err := os.WriteFile(verdictPath, correct, 0o600); err != nil {
		t.Fatal(err)
	}
	client.Gate.VerdictSHA256 = bytesSHA256(correct)
	out, err := client.DeliverWithRetry(context.Background(), spool, id)
	if err != nil || out.Kind != "accepted" {
		t.Fatalf("correct verdict outcome=%+v err=%v", out, err)
	}
	if posts.Load() != 1 {
		t.Fatalf("correct verdict posts=%d", posts.Load())
	}
}

func TestDeliverAlreadyInFlightBusyDoesNotRestoreAnotherLease(t *testing.T) {
	id := "other-owner-in-flight"
	payload := []byte(`{"report_id":"other-owner-in-flight","status":"NO_NEW_DATA","items":[]}`)
	var posts atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	gate := testDeliveryGate(t, dir, id, payload)
	kind, held, err := spool.AcquireInFlight(id, 41)
	if err != nil || kind != "proceed" {
		t.Fatalf("other owner acquire kind=%s rec=%+v err=%v", kind, held, err)
	}
	client := &Client{
		Cfg:  DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client(), MaxAttempts: 1},
		Gate: gate,
	}
	out, err := client.DeliverWithRetry(context.Background(), spool, id)
	if !errors.Is(err, ErrSpoolBusy) || out.Kind != "busy" {
		t.Fatalf("contender outcome=%+v err=%v", out, err)
	}
	if posts.Load() != 0 {
		t.Fatalf("busy contender posted %d times", posts.Load())
	}
	after, err := spool.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != SpoolInFlight || after.Attempts != 41 {
		t.Fatalf("contender stole/restored another lease: state=%s attempts=%d", after.State, after.Attempts)
	}
	if !bytesEqual(after.Payload, payload) {
		t.Fatal("busy contender changed payload bytes")
	}
}
