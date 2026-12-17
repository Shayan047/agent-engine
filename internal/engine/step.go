// Package engine runs agent code durably: each finished step is saved, and a
// re-execution after a crash answers already-finished steps from the diary.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Shayan047/agent-engine/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNonDeterminism means the agent code no longer matches the run's history
// (e.g. a step was inserted while the run was halfway). Replaying on would hand
// one step's saved result to a different step, so we stop instead.
var ErrNonDeterminism = errors.New("engine: agent code does not match the run's history")

// ErrStepTimeout means a step's work ran past its time limit. It's temporary:
// nothing was saved, and the next execution redoes the step with the SAME key
// (the call may have succeeded just before we gave up; the key makes that safe).
var ErrStepTimeout = errors.New("engine: step timed out")

// StepError is a failed attempt of a step, carrying its attempt number up to
// the worker, which uses it to decide how long to wait before the next try.
// Unwrap lets errors.Is still find the cause (ErrStepTimeout, ErrFenced, ...).
type StepError struct {
	Step    string
	Attempt int // 1 = the first try failed
	Err     error
}

func (e *StepError) Error() string {
	return fmt.Sprintf("step %q, attempt %d: %v", e.Step, e.Attempt, e.Err)
}

func (e *StepError) Unwrap() error { return e.Err }

// DefaultStepTimeout applies to every step that doesn't set its own. A timeout
// is there to catch HUNG calls, not slow ones: give a step a limit well above
// its slowest normal time (an LLM call may need minutes), or slow-but-healthy
// calls get cut off and paid for again.
const DefaultStepTimeout = 30 * time.Second

// StepOption changes one Step call, e.g. engine.Timeout(3*time.Minute).
type StepOption func(*stepConfig)

type stepConfig struct {
	timeout time.Duration
}

// Timeout sets this step's time limit instead of DefaultStepTimeout.
func Timeout(d time.Duration) StepOption {
	return func(c *stepConfig) { c.timeout = d }
}

// Run is ONE execution of an agent's code for a run. After a crash, a new
// Run is made for the same run id; it starts from the top of the agent code.
type Run struct {
	pool     *pgxpool.Pool
	ID       int64
	fence    int64           // the claim's fencing token, shown on every save (0 = never claimed)
	Input    json.RawMessage // what the run was started with, e.g. {"order_id": 123}
	saved    []store.Event   // the run's StepCompleted events, in order
	cursor   int             // how many Step calls this execution has made so far
	lastSeq  int             // highest event seq in the diary; next save is lastSeq+1
	failures int             // failed attempts of the CURRENT step (StepFailed since the last StepCompleted)
}

// stepPayload is what a StepCompleted event stores: which step, and its result.
type stepPayload struct {
	Name   string          `json:"name"`
	Result json.RawMessage `json:"result"`
}

// failPayload is what a StepFailed event stores: one failed attempt of a step.
// It's a note for counting (and debugging), never replayed as a result.
type failPayload struct {
	Name    string `json:"name"`
	Attempt int    `json:"attempt"` // 1 = the first try failed
	Error   string `json:"error"`
}

// Resume loads a run's diary so its agent code can be executed (again).
func Resume(ctx context.Context, pool *pgxpool.Pool, runID int64) (*Run, error) {
	history, err := store.LoadHistory(ctx, pool, runID)
	if err != nil {
		return nil, err
	}
	r := &Run{pool: pool, ID: runID}
	for _, ev := range history {
		switch ev.Type {
		case "RunStarted": // event #1 holds the run's input (the ingredients)
			r.Input = ev.Payload
		case "StepCompleted":
			r.saved = append(r.saved, ev)
			r.failures = 0 // a new step starts with a clean count
		case "StepFailed":
			r.failures++ // not added to saved: replay matches finished steps only
		}
		r.lastSeq = ev.Seq
	}
	return r, nil
}

// Step runs one step of the agent, or replays it from the diary.
//
// Matching is by position: the Nth Step call of this execution corresponds to
// the Nth saved step. If it was saved, `work` is NOT called (no second LLM
// call, no second Stripe refund) and the saved result is returned instead.
//
// work receives the step's idempotency key (e.g. "run42-step2"), to pass on
// to any outside service that supports one (Stripe's Idempotency-Key).
//
// work gets a ctx that is cancelled after the step's timeout (opts), so a hung
// call stops instead of holding the run's lease forever.
//
// (Go methods can't have type parameters, so this is a function taking r.)
func Step[T any](ctx context.Context, r *Run, name string,
	work func(ctx context.Context, key string) (T, error), opts ...StepOption) (T, error) {
	var zero T
	i := r.cursor
	r.cursor++

	cfg := stepConfig{timeout: DefaultStepTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}

	// Replay: this step already happened before the crash.
	if i < len(r.saved) {
		return replay[T](r, i, name)
	}

	// Told to stop (lost lease, shutdown)? Then start nothing new. The work
	// might ignore ctx, so we don't leave it to the work to notice.
	if err := ctx.Err(); err != nil {
		return zero, err
	}

	// Live: do the work for real. If it fails, no result is saved (only a
	// StepFailed note), so the next execution will try this step again.
	//
	// The key is built ONLY from things every execution agrees on: the run id
	// and this step's position. A crash before the save → the next execution
	// (any worker) redoes this step with the SAME key, so the outside world
	// can recognise the repeat. A random id would be new each time: useless.
	key := fmt.Sprintf("run%d-step%d", r.ID, i+1)

	// The work gets a child ctx that cancels itself at the deadline. That only
	// stops work that listens to ctx (Go can't kill a goroutine): a client
	// that ignores ctx still hangs.
	workCtx, cancel := context.WithTimeout(ctx, cfg.timeout)
	result, err := work(workCtx, key)
	cancel() // free the timer now; the save below must NOT use workCtx
	if err != nil {
		// OUR deadline hit, and the parent is fine (not a lost lease or
		// Ctrl+C): say so clearly, keeping the work's own error too.
		if errors.Is(workCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = fmt.Errorf("%w: step %q after %s: %w", ErrStepTimeout, name, cfg.timeout, err)
		}
		return zero, r.recordFailure(ctx, name, err)
	}

	// ⚠️ Stage 1 gap: a crash HERE (work done, not yet saved) means the work
	// runs again on the next execution. Stage 2 closes this for side effects.
	data, err := json.Marshal(result)
	if err != nil {
		return zero, fmt.Errorf("engine: step %q: encode result: %w", name, err)
	}
	seq := r.lastSeq + 1
	// A single write, so the pool is enough (no transaction needed).
	if err := store.AppendEvent(ctx, r.pool, r.ID, r.fence, seq, "StepCompleted",
		stepPayload{Name: name, Result: data}); err != nil {
		return zero, err
	}
	r.lastSeq = seq
	return result, nil
}

// replay returns saved step i's result, without doing any work.
func replay[T any](r *Run, i int, name string) (T, error) {
	var zero T
	var p stepPayload
	if err := json.Unmarshal(r.saved[i].Payload, &p); err != nil {
		return zero, fmt.Errorf("engine: step %q: bad saved payload: %w", name, err)
	}
	// Position says WHICH saved step this is; the name checks it's the
	// step the code thinks it is. Mismatch → the code changed: stop.
	if p.Name != name {
		return zero, fmt.Errorf("%w: run %d, step %d: code asks for %q but history has %q",
			ErrNonDeterminism, r.ID, i+1, name, p.Name)
	}
	var result T
	if err := json.Unmarshal(p.Result, &result); err != nil {
		return zero, fmt.Errorf("engine: step %q: decode saved result: %w", name, err)
	}
	return result, nil
}

// recordFailure writes a StepFailed note for a failed attempt, so the attempt
// count survives crashes and worker changes (an in-memory counter wouldn't).
// It returns a *StepError with the attempt number (joined with the note's own
// error if that failed).
//
// Not recorded: a lost lease or shutdown (ctx pressed), which isn't the step's
// fault, and a crash, which can't write anything. So the count can only be too
// LOW (one extra retry at worst), never too high.
func (r *Run) recordFailure(ctx context.Context, name string, stepErr error) error {
	if ctx.Err() != nil {
		return stepErr
	}
	attempt := r.failures + 1
	seq := r.lastSeq + 1
	if err := store.AppendEvent(ctx, r.pool, r.ID, r.fence, seq, "StepFailed",
		failPayload{Name: name, Attempt: attempt, Error: stepErr.Error()}); err != nil {
		// Keep both: the worker must still see ErrFenced (run isn't ours).
		return &StepError{Step: name, Attempt: attempt,
			Err: fmt.Errorf("%w (recording the failure: %w)", stepErr, err)}
	}
	r.lastSeq = seq
	r.failures = attempt
	return &StepError{Step: name, Attempt: attempt, Err: stepErr}
}
