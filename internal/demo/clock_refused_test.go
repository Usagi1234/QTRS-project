package demo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// steppedVenue refuses timestamps more than a second away from its own clock,
// which can be moved while the client runs.
func steppedVenue(t *testing.T) (*Client, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var ahead, orders atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UnixMilli() + ahead.Load()
		if r.URL.Path == PathTime {
			_ = json.NewEncoder(w).Encode(map[string]int64{"serverTime": now})
			return
		}
		_ = r.ParseForm()
		ts, _ := strconv.ParseInt(r.Form.Get("timestamp"), 10, 64)
		if d := now - ts; d > 1000 || d < -1000 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":-1021,"msg":"Timestamp"}`))
			return
		}
		if r.Method == http.MethodPost {
			orders.Add(1)
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	c, err := NewLoopbackClientForTest(srv.URL, testCreds())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.SyncClock(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c, &ahead, &orders
}

func TestAReadSurvivesAClockThatMoved(t *testing.T) {
	c, ahead, _ := steppedVenue(t)
	ahead.Store(9000)
	if _, err := c.Positions(context.Background(), "XAUUSDT"); err != nil {
		t.Fatalf("the read must be repeated with the corrected time: %v", err)
	}
}

func TestAnOrderWithARefusedTimestampCanBeSentAgain(t *testing.T) {
	c, ahead, orders := steppedVenue(t)
	o := &OrderClient{c: c, activation: LoopbackActivation(c)}
	ahead.Store(-9000)
	send := func() error {
		return o.request(context.Background(), http.MethodPost, PathOrder, nil, nil)
	}
	err := send()
	if ClassifyOrderError(err) != OrderRetryable || orders.Load() != 0 {
		t.Fatalf("outcome %s, orders %d: %v", ClassifyOrderError(err), orders.Load(), err)
	}
	if err := send(); err != nil || orders.Load() != 1 {
		t.Fatalf("the next attempt must use the corrected time: %v, orders %d", err, orders.Load())
	}
}

func TestARefusedTimestampIsNeverATerminalRejection(t *testing.T) {
	for _, c := range []struct {
		err  error
		want OrderOutcome
	}{
		{&VenueError{Status: 400, Code: -1021}, OrderRetryable},
		{ErrClockSkew, OrderRetryable},
		{&VenueError{Status: 500, Code: -1021}, OrderUnknown},
		{errors.Join(ErrOrderOutcomeUnknown, ErrClockSkew), OrderUnknown},
		{&VenueError{Status: 400, Code: -2022}, OrderTerminalReject},
	} {
		if got := ClassifyOrderError(c.err); got != c.want {
			t.Errorf("%v: %s, want %s", c.err, got, c.want)
		}
	}
}
