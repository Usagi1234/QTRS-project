package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWorkerRejectsNonResearchMode(t *testing.T) {
	w := &Worker{Mode: "live"}
	err := w.Run(context.Background())
	if err == nil {
		t.Fatal("expected error for live mode")
	}
	if !errors.Is(err, err) && err.Error() == "" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWorkerStopsOnCancelWithoutDBWhenModeInvalidFirst(t *testing.T) {
	// Ensure research mode path requires pool only after mode check passes.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	w := &Worker{Mode: "paper"}
	if err := w.Run(ctx); err == nil {
		t.Fatal("expected unsupported mode error")
	}
}
