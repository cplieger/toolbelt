package toolbelt

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/cplieger/go/textsafe"
)

const (
	// jobRingLines and jobRingBytes cap each job's retained output for
	// reload-resume; the oldest lines go first.
	jobRingLines = 500
	jobRingBytes = 256 << 10
	// outputBatchBytes caps one OnJobOutput batch, its drop note included;
	// the lines past it are dropped from the stream (the ring still keeps
	// them) and counted.
	outputBatchBytes = 256 << 10
	// jobQueueCap bounds queued (not yet running) jobs; a reconcile is
	// exempt because enqueue coalesces it to one.
	jobQueueCap = 8
	// jobHistory bounds finished jobs kept for the jobs endpoint.
	jobHistory = 10
	// outputFlushEvery coalesces output lines into callback batches so
	// a chatty install (npm progress) can't flood the consumer.
	outputFlushEvery = 150 * time.Millisecond
	// jobTimeout bounds one job run. Generous: a reconcile job may
	// install several cold runtimes back to back.
	jobTimeout = 30 * time.Minute
)

// job is the internal mutable job record.
type job struct {
	id    string
	kind  string
	names []string
	// covers is the FULL set of tools an install job touches: the
	// requested names plus every dependency the plan pulled in. Set by
	// the worker once the plan is computed, so the per-row "installing"
	// flag reaches a dependency the user never named. Empty on jobs that
	// resolve no plan, where names is the whole answer.
	//
	// It is deliberately not merged into names: names is the REQUEST, it
	// is on the wire, and a consumer renders the job headline from it.
	covers []string
	state  string
	err    string
	// failure is the error a failed job ended on: nil for a cancellation
	// or a timeout, which err alone describes.
	failure error
	// done closes when the job's terminal view is published in final,
	// both by pushRecentLocked under mu; a Wait holding the job reads
	// final after <-done, so the history cap cannot take its answer.
	done  chan struct{}
	final *Job
	// cause records WHO cancelled the job. It is written at the
	// cancellation site BEFORE the job's context is cancelled, so the
	// finalizer in runOne can attribute a cancellation it only observes
	// as a dead context. CancelUnknown until a site names it.
	cause   CancelCause
	created time.Time
	started time.Time
	ended   time.Time

	// removed carries the manifest entries an uninstall job acts on —
	// the entries are already deleted from the manifest by the time
	// the job runs, and source-specific cleanup (npm/pip uninstalls,
	// manual uninstall commands) needs them.
	removed map[string]Tool

	cancel context.CancelFunc

	// ring is a circular buffer of the most recent output lines: ringLen
	// of them from ringStart, ringBytes long in all.
	ring      []string
	ringStart int
	ringLen   int
	ringBytes int

	// reserved marks a job holding its place in pending before publish:
	// it is not runnable, and no view, Wait or cancel can see it.
	reserved bool
}

// appendLine adds line, evicting the oldest lines past jobRingLines or
// jobRingBytes. The newest line is always kept.
func (j *job) appendLine(line string) {
	if j.ring == nil {
		j.ring = make([]string, jobRingLines)
	}
	for j.ringLen > 0 && (j.ringLen == jobRingLines || j.ringBytes+len(line) > jobRingBytes) {
		j.ringBytes -= len(j.ring[j.ringStart])
		j.ring[j.ringStart] = ""
		j.ringStart = (j.ringStart + 1) % jobRingLines
		j.ringLen--
	}
	j.ring[(j.ringStart+j.ringLen)%jobRingLines] = line
	j.ringLen++
	j.ringBytes += len(line)
}

func (j *job) tail() []string {
	out := make([]string, j.ringLen)
	for i := range out {
		out[i] = j.ring[(j.ringStart+i)%jobRingLines]
	}
	return out
}

func (j *job) view(withTail bool) *Job {
	v := &Job{
		ID:          j.id,
		Kind:        j.kind,
		Names:       append([]string{}, j.names...),
		State:       j.state,
		Error:       j.err,
		CancelCause: j.cause,
		CreatedAt:   j.created.UnixMilli(),
		failure:     j.failure,
	}
	if rl, ok := errors.AsType[*GitHubRateLimitError](j.failure); ok {
		w := rl.Wire()
		v.ErrorCode, v.RateLimit = ErrorCodeGitHubRateLimited, &w
	} else if errors.Is(j.failure, ErrDpkgInterrupted) {
		v.ErrorCode = ErrorCodeDpkgInterrupted
	} else if errors.Is(j.failure, ErrAptUnavailable) {
		v.ErrorCode = ErrorCodeAptUnavailable
	}
	if !j.started.IsZero() {
		v.StartedAt = j.started.UnixMilli()
	}
	if !j.ended.IsZero() {
		v.EndedAt = j.ended.UnixMilli()
	}
	if withTail {
		v.OutputTail = j.tail()
	}
	return v
}

// jobQueue serializes tool work: one job runs at a time, in order.
type jobQueue struct {
	// onChanged receives every state transition. It is called under the
	// queue lock so transitions arrive in strict order — it MUST NOT
	// block (a fan-out to slow consumers belongs behind a ring/buffer
	// on the consumer side; marotte's SSE hub append is non-blocking).
	onChanged func(*Job)
	onOutput  func(jobID string, lines []string)
	log       *slog.Logger
	active    *job
	// terminal keeps finished jobs' final views by id, past the recent
	// ring, for a Wait that starts after its job ended. Its cap bounds
	// memory only: a Wait already blocked holds the job itself.
	terminal map[string]*Job
	wake     chan struct{}
	run      func(ctx context.Context, j *job, output func(string)) error
	pending  []*job
	recent   []*job
	// wg waits for the worker to exit (wait); stopped signals it to stop.
	wg      sync.WaitGroup
	nextID  int
	mu      sync.Mutex
	stopped bool
}

func newJobQueue(onChanged func(*Job), onOutput func(string, []string), log *slog.Logger,
	run func(ctx context.Context, j *job, output func(string)) error,
) *jobQueue {
	q := &jobQueue{
		onChanged: onChanged,
		onOutput:  onOutput,
		log:       log,
		run:       run,
		wake:      make(chan struct{}, 1),
	}
	q.wg.Go(q.worker)
	return q
}

// Enqueue adds a runnable job. A queued reconcile reads the manifest when it
// starts, so it is returned instead of a second one; that bounds reconciles
// to one queued job, so they are exempt from jobQueueCap and fail only on
// shutdown. Any other kind also fails on a full queue.
func (q *jobQueue) Enqueue(kind string, names []string) (*Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if kind == JobKindReconcile && !q.stopped {
		for _, j := range q.pending {
			if j.kind == JobKindReconcile && !j.reserved {
				return j.view(false), nil
			}
		}
	}
	j, err := q.reserveLocked(kind, names, nil)
	if err != nil {
		return nil, err
	}
	return q.publishLocked(j), nil
}

// reserve admits a job and holds its place in the run order without
// making it runnable or visible, so a caller can commit the state the job
// acts on before the worker may start it. Every reservation ends in
// exactly one publish or release; until then the worker waits behind it.
func (q *jobQueue) reserve(kind string, names []string, removed map[string]Tool) (*job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.reserveLocked(kind, names, removed)
}

func (q *jobQueue) reserveLocked(kind string, names []string, removed map[string]Tool) (*job, error) {
	if q.stopped {
		return nil, ErrShuttingDown
	}
	if kind != JobKindReconcile && len(q.pending) >= jobQueueCap {
		return nil, ErrQueueFull
	}
	q.nextID++
	j := &job{
		id:       fmt.Sprintf("tj-%d-%d", time.Now().UnixMilli(), q.nextID),
		kind:     kind,
		names:    append([]string{}, names...),
		state:    JobQueued,
		created:  time.Now(),
		removed:  removed,
		done:     make(chan struct{}),
		reserved: true,
	}
	q.pending = append(q.pending, j)
	return j, nil
}

// publish makes a reserved job runnable and visible. After stop it
// returns the job cancelled by shutdown, as if queued and drained.
func (q *jobQueue) publish(j *job) *Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.publishLocked(j)
}

func (q *jobQueue) publishLocked(j *job) *Job {
	j.reserved = false
	q.notifyLocked(j)
	if q.stopped {
		q.removePendingLocked(j)
		q.dropQueuedLocked(j, CancelShutdown)
		return j.view(false)
	}
	q.wakeWorker()
	return j.view(false)
}

// release abandons a reservation without trace; nil is a no-op so a caller
// can release whatever its failed transaction reserved.
func (q *jobQueue) release(j *job) {
	if j == nil {
		return
	}
	q.mu.Lock()
	q.removePendingLocked(j)
	q.mu.Unlock()
	q.wakeWorker()
}

func (q *jobQueue) removePendingLocked(j *job) {
	if i := slices.Index(q.pending, j); i >= 0 {
		q.pending = slices.Delete(q.pending, i, i+1)
	}
}

func (q *jobQueue) wakeWorker() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// firstQueuedLocked returns the oldest published queued job, or nil.
func (q *jobQueue) firstQueuedLocked() *job {
	for _, j := range q.pending {
		if !j.reserved {
			return j
		}
	}
	return nil
}

// noteCancelLocked attributes a cancellation to cause. Caller holds the
// queue lock. A job already in a terminal state is left alone (a late
// stop must not stamp a cancel cause on a finished job), and the
// FIRST cause wins so a race between an operator cancel and shutdown
// stays attributed to the operator.
func (j *job) noteCancelLocked(cause CancelCause) {
	if j.state != JobQueued && j.state != JobRunning {
		return
	}
	if j.cause == CancelUnknown {
		j.cause = cause
	}
}

// Cancel aborts a queued or running job by id. This is the
// Engine.CancelJob path (the httpapi cancel route and direct callers),
// so the cancellation is attributed to CancelCaller.
func (q *jobQueue) Cancel(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != nil && q.active.id == id && q.active.cancel != nil {
		q.active.noteCancelLocked(CancelCaller) // recorded before the context dies
		q.active.cancel()                       // worker finalizes state + notifies
		return true
	}
	for i, j := range q.pending {
		if j.id != id || j.reserved {
			continue
		}
		q.pending = append(q.pending[:i], q.pending[i+1:]...)
		q.dropQueuedLocked(j, CancelCaller)
		return true
	}
	return false
}

// dropQueuedLocked finalizes a job that never ran as cancelled, with its
// cause attributed, and publishes the transition. Caller holds mu.
func (q *jobQueue) dropQueuedLocked(j *job, cause CancelCause) {
	j.noteCancelLocked(cause)
	j.state = JobCancelled
	j.ended = time.Now()
	q.pushRecentLocked(j)
}

// Active returns the running (or oldest queued) job, if any.
func (q *jobQueue) Active() *Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != nil {
		return q.active.view(false)
	}
	if j := q.firstQueuedLocked(); j != nil {
		return j.view(false)
	}
	return nil
}

// Snapshot lists the active job (with output tail) and recent history.
func (q *jobQueue) Snapshot() (active *Job, recent []*Job) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active != nil {
		active = q.active.view(true)
	} else if j := q.firstQueuedLocked(); j != nil {
		active = j.view(true)
	}
	for _, r := range slices.Backward(q.recent) {
		recent = append(recent, r.view(true))
	}
	return active, recent
}

// InstallingSet returns the tool names covered by the active + queued
// jobs (drives the per-row "installing" flag). An install job reports
// its resolved plan once the worker has one, so an adopted or
// auto-enabled dependency shows as installing instead of sitting there
// as an inert not-installed row while its install is in flight.
func (q *jobQueue) InstallingSet() map[string]bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := map[string]bool{}
	add := func(j *job) {
		if j.reserved || j.kind == JobKindUninstall || j.kind == JobKindDisable {
			return
		}
		names := j.names
		if len(j.covers) > 0 {
			names = j.covers
		}
		for _, n := range names {
			out[n] = true
		}
	}
	if q.active != nil {
		add(q.active)
	}
	for _, j := range q.pending {
		add(j)
	}
	return out
}

// setCovers records an install job's resolved plan and publishes the
// change. The publish matters: plan resolution happens after the
// queued -> running transition, so without it a consumer holds a row
// set that predates the plan until the job ends.
func (q *jobQueue) setCovers(j *job, names []string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	j.covers = append([]string{}, names...)
	q.notifyLocked(j)
}

// Wait blocks until the job ends and returns a copy of its terminal view,
// or ctx.Err() when ctx ends first; a job that has already ended wins over a
// cancelled ctx. An id the queue does not know (never enqueued, still
// reserved, or ended and dropped from terminal before this call) returns
// ErrUnknownJob.
func (q *jobQueue) Wait(ctx context.Context, id string) (*Job, error) {
	final, live := q.waitTarget(id)
	if final != nil {
		return final.clone(), nil
	}
	if live == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownJob, id)
	}
	// Go picks a ready select case at random, so a ctx exit re-checks
	// done: the job may have ended before this call or before the waiter
	// ran.
	select {
	case <-live.done:
		return live.final.clone(), nil
	case <-ctx.Done():
		select {
		case <-live.done:
			return live.final.clone(), nil
		default:
			return nil, ctx.Err()
		}
	}
}

// waitTarget resolves id to a finished job's terminal view or to the
// published job, active or queued, to block on; both nil when Wait must
// not see the id.
func (q *jobQueue) waitTarget(id string) (final *Job, live *job) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if v, ok := q.terminal[id]; ok {
		return v, nil
	}
	if q.active != nil && q.active.id == id {
		return nil, q.active
	}
	for _, j := range q.pending {
		if j.id == id && !j.reserved {
			return nil, j
		}
	}
	return nil, nil
}

// stop refuses new jobs and tells the worker to exit after the current job,
// whose context it cancels so a stop isn't held for a slow download; it does
// not wait (wait). Every job the stop cancels, the running one and the queued
// ones the worker drains, is attributed to CancelShutdown.
func (q *jobQueue) stop() {
	q.mu.Lock()
	q.stopped = true
	if q.active != nil && q.active.cancel != nil {
		q.active.noteCancelLocked(CancelShutdown)
		q.active.cancel()
	}
	q.mu.Unlock()
	q.wakeWorker()
}

// wait returns once the worker has exited. Call it after stop.
func (q *jobQueue) wait() { q.wg.Wait() }

func (q *jobQueue) worker() {
	for {
		q.mu.Lock()
		if q.stopped {
			// Drain queued jobs as cancelled so waiters unblock; publish
			// settles a reservation.
			for _, j := range q.pending {
				if !j.reserved {
					q.dropQueuedLocked(j, CancelShutdown)
				}
			}
			q.pending = nil
			q.mu.Unlock()
			return
		}
		if len(q.pending) == 0 || q.pending[0].reserved {
			q.mu.Unlock()
			<-q.wake
			continue
		}
		j := q.pending[0]
		q.pending = q.pending[1:]
		ctx, cancel := context.WithTimeout(context.Background(), jobTimeout)
		j.cancel = cancel
		j.state = JobRunning
		j.started = time.Now()
		q.active = j
		q.notifyLocked(j)
		q.mu.Unlock()

		q.runOne(ctx, j)
		cancel()

		q.mu.Lock()
		q.active = nil
		q.pushRecentLocked(j)
		q.mu.Unlock()
	}
}

// withDropNote ends a batch of lines, size bytes long, that dropped n more
// with a note counting them, dropping its last lines until the note fits
// outputBatchBytes.
func withDropNote(lines []string, size, n int) []string {
	note := func() string { return fmt.Sprintf("[%d output lines dropped: output outran the stream]", n) }
	for len(lines) > 0 && size+len(note()) > outputBatchBytes {
		size -= len(lines[len(lines)-1])
		lines = lines[:len(lines)-1]
		n++
	}
	return append(lines, note())
}

// runOne executes a job, capping each output line at outputLineCap before
// the ring or a batch keeps it, and coalescing the lines into callback
// batches of at most outputBatchBytes. A batch that dropped lines ends with
// a note counting them, made room for by dropping its last lines.
func (q *jobQueue) runOne(ctx context.Context, j *job) {
	var outMu sync.Mutex
	var batch []string
	var batchBytes, dropped int
	flush := func() {
		outMu.Lock()
		lines := batch
		if dropped > 0 {
			lines = withDropNote(lines, batchBytes, dropped)
		}
		batch, batchBytes, dropped = nil, 0, 0
		outMu.Unlock()
		if len(lines) == 0 || q.onOutput == nil {
			return
		}
		q.onOutput(j.id, lines)
	}
	done := make(chan struct{})
	// flushed closes after the ticker goroutine's FINAL flush() returns;
	// runOne waits on it before publishing terminal state, or a consumer
	// could see tool_job_output arrive after tool_job_changed said the
	// job was done. flush() takes only outMu, never
	// q.mu, so waiting here cannot deadlock against the finalize.
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		t := time.NewTicker(outputFlushEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				flush()
				return
			case <-t.C:
				flush()
			}
		}
	}()

	// The one place job output is cleaned: installers print upstream text,
	// and both the ring and onOutput carry it to a display.
	output := func(line string) {
		line = textsafe.SanitizeSingleLine(capLine(line))
		q.mu.Lock()
		j.appendLine(line)
		q.mu.Unlock()
		outMu.Lock()
		if batchBytes+len(line) > outputBatchBytes {
			dropped++
		} else {
			batch = append(batch, line)
			batchBytes += len(line)
		}
		outMu.Unlock()
	}

	err := q.run(ctx, j, output)
	close(done)
	<-flushed

	// Finalize under the queue lock: Snapshot/Active read the active
	// job's fields (via view) under q.mu, so unlocked writes here race
	// with a concurrent jobs poll.
	q.mu.Lock()
	j.ended = time.Now()
	switch {
	case err == nil:
		j.state = JobDone
	case errors.Is(ctx.Err(), context.Canceled):
		j.state = JobCancelled
		j.err = "cancelled"
		// The cause was recorded by whoever cancelled; a context killed
		// by a path that names none stays unknown rather than defaulting
		// to shutdown.
		q.log.Info("toolbelt: job cancelled", "job", j.id, "kind", j.kind, "cause", j.cause.String())
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		j.state = JobFailed
		j.err = fmt.Sprintf("timed out after %s", jobTimeout)
		q.log.Warn("toolbelt: job timed out", "job", j.id, "kind", j.kind)
	default:
		j.state = JobFailed
		j.err = storedError(err)
		j.failure = err
		q.log.Warn("toolbelt: job failed", "job", j.id, "kind", j.kind, "error", loggedError(err))
	}
	if j.state != JobCancelled {
		// A cancellation that lost the race (the job finished, timed out,
		// or failed first) must not leave a cause on a result that was
		// not a cancellation.
		j.cause = CancelUnknown
	}
	q.mu.Unlock()
}

// pushRecentLocked is a job's one terminal publication: it appends to
// history with the cap applied, records the terminal view, tells
// onChanged, and only then releases the job's waiters, so a Wait return
// means the consumer already saw the terminal state. Caller holds mu.
func (q *jobQueue) pushRecentLocked(j *job) {
	q.recent = append(q.recent, j)
	if len(q.recent) > jobHistory {
		q.recent = q.recent[len(q.recent)-jobHistory:]
	}
	if q.terminal == nil {
		q.terminal = map[string]*Job{}
	}
	// Terminal views keep the output tail: Wait consumers (boot gates,
	// EnsureInstalled) want the lines for logs and error context.
	j.final = j.view(true)
	q.terminal[j.id] = j.final
	q.notifyLocked(j)
	close(j.done)
	// Bound the map: keep terminal states for at most 4x the history
	// window by evicting ids that fell out of recent long ago.
	if len(q.terminal) > 4*jobHistory {
		keep := map[string]bool{}
		for _, r := range q.recent {
			keep[r.id] = true
		}
		if q.active != nil {
			keep[q.active.id] = true
		}
		for id := range q.terminal {
			if !keep[id] {
				delete(q.terminal, id)
			}
		}
	}
}

// notifyLocked invokes the state-transition callback. Caller holds mu.
// The call is synchronous so transitions reach the consumer in strict
// order; the callback must not block (see the field doc).
func (q *jobQueue) notifyLocked(j *job) {
	if q.onChanged == nil {
		return
	}
	q.onChanged(j.view(false))
}
