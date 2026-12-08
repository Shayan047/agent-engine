package engine

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
)

// The worker finds runs nobody told it about, completes them, and retries a
// run whose step failed temporarily on a later pass.
func TestWorkerPicksUpAndRetries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := testPool(t)

	// A unique agent name, so this worker ignores runs other tests create.
	agentName := fmt.Sprintf("worker-test-%d", time.Now().UnixNano())
	var emailAttempts atomic.Int32 // shared between goroutines, so atomic
	agent := func(ctx context.Context, r *Run) error {
		if _, err := Step(ctx, r, "decide", func(context.Context, string) (string, error) { return "approve", nil }); err != nil {
			return err
		}
		_, err := Step(ctx, r, "email", func(context.Context, string) (bool, error) {
			if emailAttempts.Add(1) == 1 {
				return false, errors.New("mail server down") // first try fails
			}
			return true, nil
		})
		return err
	}

	runA, _ := store.StartRun(ctx, pool, agentName+"-order-1", agentName, map[string]int{"order_id": 1})
	runB, _ := store.StartRun(ctx, pool, agentName+"-order-2", agentName, map[string]int{"order_id": 2})

	workerCtx, stopWorker := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		RunWorker(workerCtx, pool, Registry{agentName: agent}, 20*time.Millisecond, t.Logf)
		close(done)
	}()

	// Wait until both runs are completed (or give up).
	for {
		a, _ := store.RunStatus(ctx, pool, runA)
		b, _ := store.RunStatus(ctx, pool, runB)
		if a == "completed" && b == "completed" {
			break
		}
		if ctx.Err() != nil {
			t.Fatalf("timed out: run A %s, run B %s", a, b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stopWorker()
	<-done // the worker returns once told to stop

	// One email failed once and was retried on a later pass: 3 attempts in total.
	if n := emailAttempts.Load(); n != 3 {
		t.Fatalf("email attempts = %d, want 3", n)
	}
}
