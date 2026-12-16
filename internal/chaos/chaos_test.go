// Package chaos kills REAL worker processes at random moments and checks
// that nothing breaks. We don't choose where the crash lands: the dice do.
package chaos

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shayan047/agent-engine/internal/db"
	"github.com/Shayan047/agent-engine/internal/fakemail"
	"github.com/Shayan047/agent-engine/internal/fakestripe"
	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/Shayan047/agent-engine/internal/testutil"
)

const (
	numRuns    = 30 // enough work that the crew is still busy while the kills land
	numWorkers = 3  // running at the same time, sharing the runs and the outbox
	maxKills   = 40 // then the crew finishes whatever is left in peace
)

// lockedBuffer collects the output of several worker processes at once:
// each process's output is copied in by its own goroutine, so writes are locked.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestChaosKillWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pool, err := db.Connect(ctx, db.DefaultURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	stripe, err := fakestripe.New(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	mailbox, err := fakemail.New(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Build the real worker program, the same one you run by hand.
	bin := filepath.Join(t.TempDir(), "worker")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", bin,
		"github.com/Shayan047/agent-engine/cmd/engine").CombinedOutput(); err != nil {
		t.Fatalf("build worker: %v\n%s", err, out)
	}

	// 2. Ten refund runs under an agent name of our own, so the worker
	// ignores every other run in the database (and other tests ignore ours).
	agent := fmt.Sprintf("refund-chaos-%d", time.Now().UnixNano())
	orders := make([]int64, numRuns)
	runIDs := make([]int64, numRuns)
	for i := range orders {
		orders[i] = testutil.UniqueID(t, ctx, pool) // orders no other test uses
		runIDs[i], err = store.StartRun(ctx, pool, fmt.Sprintf("%s-order-%d", agent, i),
			agent, map[string]int64{"order_id": orders[i]})
		if err != nil {
			t.Fatal(err)
		}
	}

	// 3. Start a crew of workers; every so often kill one at random and start
	// a replacement.
	var output lockedBuffer // everything every worker printed
	startWorker := func() *exec.Cmd {
		cmd := exec.Command(bin)
		cmd.Env = append(os.Environ(),
			"STEP_DELAY=60ms", "POLL_EVERY=50ms", "AGENT_NAME="+agent,
			"LEASE=1s") // a killed worker's run comes back after 1s (a run takes ~0.3s)
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	// Finished = every run completed AND every one of their emails marked sent
	// (a run can complete before the sender has delivered its email).
	finished := func() bool {
		var completed, unsent int
		pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE agent = $1 AND status = 'completed'`,
			agent).Scan(&completed)
		pool.QueryRow(ctx, `SELECT count(*) FROM outbox o JOIN runs r ON r.id = o.run_id
			WHERE r.agent = $1 AND o.sent_at IS NULL`, agent).Scan(&unsent)
		return completed == numRuns && unsent == 0
	}

	crew := make([]*exec.Cmd, numWorkers)
	for i := range crew {
		crew[i] = startWorker()
	}
	kills := 0
	for kills < maxKills && !finished() {
		time.Sleep(time.Duration(150+rand.IntN(450)) * time.Millisecond)
		i := rand.IntN(numWorkers)
		crew[i].Process.Kill() // instant: no cleanup, open transactions abandoned
		crew[i].Wait()
		kills++
		crew[i] = startWorker() // a replacement, with a new name (new pid)
	}
	// No more kills: the crew finishes whatever is left.
	for !finished() && ctx.Err() == nil {
		time.Sleep(100 * time.Millisecond)
	}
	for _, cmd := range crew {
		cmd.Process.Kill()
		cmd.Wait()
	}

	// 4. The invariants: true no matter WHERE the kills landed.
	moneyMoved, emailsQueued, deliveries := 0, 0, 0
	var savedEmails []int64 // the outbox row id each run's SAVED email step points to
	for i, runID := range runIDs {
		if status, _ := store.RunStatus(ctx, pool, runID); status != "completed" {
			t.Errorf("run %d: status %q, want completed", runID, status)
		}
		n, _ := stripe.RefundCount(ctx, orders[i])
		moneyMoved += n
		if n != 1 {
			t.Errorf("run %d: money moved %d times, want exactly 1", runID, n)
		}
		history, _ := store.LoadHistory(ctx, pool, runID)
		var steps []string
		var savedEmail int64
		for _, ev := range history {
			if ev.Type == "StepCompleted" {
				var p struct {
					Name   string
					Result json.RawMessage
				}
				json.Unmarshal(ev.Payload, &p)
				steps = append(steps, p.Name)
				if p.Name == "email" {
					json.Unmarshal(p.Result, &savedEmail) // Enqueue saves the outbox row id
				}
			}
		}
		savedEmails = append(savedEmails, savedEmail)
		if got := strings.Join(steps, ","); got != "decide,refund,email" {
			t.Errorf("run %d: saved steps %q, want decide,refund,email", runID, got)
		}
		// Exactly one "send this email" request per run, whatever was repeated.
		var queued int
		pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE run_id = $1`, runID).Scan(&queued)
		emailsQueued += queued
		if queued != 1 {
			t.Errorf("run %d: %d emails queued in the outbox, want exactly 1", runID, queued)
		}
		// No email lost: the saved step's email arrived at least once.
		n, _ = mailbox.Deliveries(ctx, savedEmail)
		deliveries += n
		if n < 1 {
			t.Errorf("run %d: email (message id %d) never arrived", runID, savedEmail)
		}
	}

	// No ghost emails: everything the mailbox got for OUR runs belongs to a
	// SAVED email step (an email for a rolled-back step would show up here).
	var ghosts int
	pool.QueryRow(ctx, `SELECT count(*) FROM fake_mailbox m
		JOIN outbox o ON o.id = m.message_id
		JOIN runs r ON r.id = o.run_id
		WHERE r.agent = $1 AND NOT (m.message_id = ANY($2))`, agent, savedEmails).Scan(&ghosts)
	if ghosts != 0 {
		t.Errorf("%d emails delivered for email steps that were never saved", ghosts)
	}

	// Duplicates only from kills: a sender marks each email right after
	// delivering it, so one kill can repeat at most the ONE email in flight.
	// Senders that didn't claim would repeat EVERY email, kill or no kill.
	if dup := deliveries - emailsQueued; dup > kills {
		t.Errorf("%d duplicate emails for %d kills: more than the kills explain", dup, kills)
	}

	// 5. Information: how often the outside world was called, and how the
	// work was shared out.
	out := output.String()
	stripeCalls := strings.Count(out, "🔴 Stripe")
	t.Logf("%d workers at once · %d kills · %d runs · %d claims (%d takeovers or retries) · "+
		"Stripe called %d times, money moved %d times · emails queued %d, delivered %d (%d duplicates)",
		numWorkers, kills, numRuns, strings.Count(out, "claimed run"), strings.Count(out, "claimed run")-numRuns,
		stripeCalls, moneyMoved, emailsQueued, deliveries, deliveries-emailsQueued)
}
