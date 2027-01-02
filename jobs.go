package toolbelt

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/scheduler/v3/admit"
	"github.com/cplieger/toolbelt/v3/internal/verdict"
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
	// jobQueueCap bounds queued (not yet running) jobs; a kind that joins is
	// exempt, neither counted nor refused, because enqueue coalesces it to
	// one.
	jobQueueCap = 8
	// jobHistory bounds finished jobs kept for the jobs endpoint.
	jobHistory = 10
	// jobWaitWindow bounds the finished jobs a Wait that starts after its
	// job ended still finds, past the jobs endpoint's history.
	jobWaitWindow = 4 * jobHistory
	// outputFlushEvery coalesces output lines into callback batches so
	// a chatty install (npm progress) can't flood the consumer.
	outputFlushEvery = 150 * time.Millisecond
	// jobTimeout bounds one job run. Generous: a reconcile job may
	// install several cold runtimes back to back.
	jobTimeout = 30 * time.Minute
)

// job is the payload of one job on the admission queue. kind, names and
// removed are set before the job is reserved and never change; covers and
// the output ring change while it runs, under jobQueue.mu.
type job struct {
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

	// removed carries the manifest entries an uninstall job acts on —
	// the entries are already deleted from the manifest by the time
	// the job runs, and source-specific cleanup (npm/pip uninstalls,
	// manual uninstall commands) needs them.
	removed map[string]Tool

	// id is set as the job starts and read only by its own run.
	id admit.ID
	// shown closes, by showOnce, when the first delivery of the job's
	// running view returns or unwinds. runOne holds the job's output until
	// then, so a consumer never gets the lines of a job before the view
	// that says it runs.
	shown chan struct{}

	// ring is a circular buffer of the most recent output lines: ringLen
	// of them from ringStart, ringBytes long in all.
	ring      []string
	ringStart int
	ringLen   int
	ringBytes int

	showOnce sync.Once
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

var (
	jobStates = map[admit.State]string{
		admit.Queued:    JobQueued,
		admit.Running:   JobRunning,
		admit.Done:      JobDone,
		admit.Failed:    JobFailed,
		admit.Cancelled: JobCancelled,
	}
	cancelCauses = map[admit.Cause]CancelCause{
		admit.CauseCaller:   CancelCaller,
		admit.CauseShutdown: CancelShutdown,
	}
)

// jobQueue serializes tool work on an admit queue: one job runs at a time,
// in reservation order.
type jobQueue struct {
	adm       *admit.Queue[*job]
	onChanged func(*Job)
	onOutput  func(jobID string, lines []string)
	log       *slog.Logger
	run       func(ctx context.Context, j *job, output func(string)) error
	endRun    context.CancelFunc
	// stopMu orders stop after every reserve in flight. A reserve runs
	// under the store lock, so it must never be the call that applies the
	// queue's shutdown: admit delivers the views a shutdown queues from
	// that call, and an OnJobChanged that reads Inventory would deadlock.
	// No call holds it while admit can deliver, so no callback waits on it.
	stopMu  sync.RWMutex
	stopped bool
	wg      sync.WaitGroup
	nextID  int        // newID's counter; admit calls newID under its own lock
	mu      sync.Mutex // guards every job's covers and output ring
}

func newJobQueue(onChanged func(*Job), onOutput func(string, []string), log *slog.Logger,
	run func(ctx context.Context, j *job, output func(string)) error,
) *jobQueue {
	q := &jobQueue{onChanged: onChanged, onOutput: onOutput, log: log, run: run}
	adm, err := admit.New(admit.Config[*job]{
		Run:   q.runOne,
		Moved: q.moved,
		// A queued reconcile or server check reads what there is to do when it
		// starts, so a later one joins it instead of queueing a second.
		Coalesce: func(queued *job, _ bool, arriving *job) bool {
			return queued.kind == arriving.kind && joins(arriving)
		},
		Exempt:    joins,
		NewID:     q.newID,
		MaxQueued: jobQueueCap,
		Finished:  jobWaitWindow,
		Timeout:   jobTimeout,
	})
	if err != nil {
		panic(err) // a constant Config admit refuses is a bug here
	}
	q.adm = adm
	ctx, cancel := context.WithCancel(context.Background())
	q.endRun = cancel
	q.wg.Go(func() {
		if err := adm.Run(ctx); err != nil {
			panic(err) // Run errs only on a second Run or with no Config.Run
		}
	})
	return q
}

// joins reports a job of a kind that waits in the queue at most once.
func joins(j *job) bool { return j.kind == JobKindReconcile || j.kind == JobKindCheckServers }

func (q *jobQueue) newID() admit.ID {
	q.nextID++
	return admit.ID(fmt.Sprintf("tj-%d-%d", time.Now().UnixMilli(), q.nextID))
}

func queueErr(err error) error {
	switch {
	case errors.Is(err, admit.ErrQueueFull):
		return ErrQueueFull
	case errors.Is(err, admit.ErrShuttingDown):
		return ErrShuttingDown
	}
	return err
}

func newJob(kind string, names []string, removed map[string]Tool) *job {
	return &job{kind: kind, names: slices.Clone(names), removed: removed, shown: make(chan struct{})}
}

// Enqueue adds a runnable job. A reconcile joins a queued reconcile and
// returns its view, so reconciles fail only on shutdown; any other kind
// also fails on a full queue.
func (q *jobQueue) Enqueue(kind string, names []string) (*Job, error) {
	// admit learns of the stop only once Run has read its context. The
	// lock is not held across Enqueue, which can deliver views.
	q.stopMu.RLock()
	stopped := q.stopped
	q.stopMu.RUnlock()
	if stopped {
		return nil, ErrShuttingDown
	}
	v, _, err := q.adm.Enqueue(newJob(kind, names, nil))
	if err != nil {
		return nil, queueErr(err)
	}
	return q.view(v, false), nil
}

// reservation names a reserved job until its publish or release; the zero
// value names none.
type reservation admit.ID

// reserve admits a job and holds its place in the run order without
// making it runnable or visible, so a caller can commit the state the job
// acts on before the worker may start it. Every reservation ends in
// exactly one publish or release; until then the worker waits behind it.
// It takes no reconcile: a reconcile can join a queued one, and a join
// reserves nothing.
func (q *jobQueue) reserve(kind string, names []string, removed map[string]Tool) (reservation, error) {
	q.stopMu.RLock()
	defer q.stopMu.RUnlock()
	if q.stopped {
		return "", ErrShuttingDown
	}
	id, _, _, err := q.adm.Reserve(newJob(kind, names, removed))
	if err != nil {
		return "", queueErr(err)
	}
	return reservation(id), nil
}

// publish makes a reserved job runnable and visible. After stop it
// returns the job cancelled by shutdown, as if queued and drained.
func (q *jobQueue) publish(r reservation) *Job {
	return q.view(q.adm.Publish(admit.ID(r)), false)
}

// release abandons a reservation without trace; the zero reservation is a
// no-op, so a caller can release whatever its failed transaction reserved.
func (q *jobQueue) release(r reservation) {
	if r != "" {
		q.adm.Release(admit.ID(r))
	}
}

// Cancel aborts a queued or running job by id. This is the
// Engine.CancelJob path (the httpapi cancel route and direct callers),
// so the cancellation is attributed to CancelCaller.
func (q *jobQueue) Cancel(id string) bool { return q.adm.Cancel(admit.ID(id)) }

// Active returns the running (or oldest queued) job, if any.
func (q *jobQueue) Active() *Job {
	active, _, _ := q.adm.Snapshot()
	if active == nil {
		return nil
	}
	return q.view(*active, false)
}

func (q *jobQueue) Snapshot() (active *Job, waiting, recent []*Job) {
	a, queued, finished := q.adm.Snapshot()
	finished = finished[:min(len(finished), jobHistory)]
	waiting, recent = make([]*Job, 0, len(queued)), make([]*Job, 0, len(finished))
	if a != nil {
		active = q.view(*a, true)
	}
	for _, v := range queued {
		// With no job running, the active one is the oldest that waits.
		if v.ID != a.ID {
			waiting = append(waiting, q.view(v, true))
		}
	}
	for _, v := range finished {
		recent = append(recent, q.view(v, true))
	}
	return active, waiting, recent
}

// InstallingSet returns the tool names covered by the active + queued
// jobs (drives the per-row "installing" flag). An install job reports
// its resolved plan once the worker has one, so an adopted or
// auto-enabled dependency shows as installing instead of sitting there
// as an inert not-installed row while its install is in flight.
func (q *jobQueue) InstallingSet() map[string]bool {
	active, jobs, _ := q.adm.Snapshot()
	if active != nil {
		jobs = append(jobs, *active)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	out := map[string]bool{}
	for _, v := range jobs {
		j := v.Job
		if j.kind == JobKindUninstall || j.kind == JobKindDisable || j.kind == JobKindOwn {
			continue
		}
		names := j.names
		if len(j.covers) > 0 {
			names = j.covers
		}
		for _, n := range names {
			out[n] = true
		}
	}
	return out
}

// setCovers records an install job's resolved plan and re-sends its view.
// The view matters: plan resolution happens after the queued -> running
// transition, so without it a consumer holds a row set that predates the
// plan until the job ends.
func (q *jobQueue) setCovers(j *job, names []string) {
	q.mu.Lock()
	j.covers = slices.Clone(names)
	q.mu.Unlock()
	q.adm.Touch(j.id)
}

// Wait backs Engine.Wait; a reserved id is ErrUnknownJob too.
func (q *jobQueue) Wait(ctx context.Context, id string) (*Job, error) {
	v, err := q.adm.Wait(ctx, admit.ID(id))
	if errors.Is(err, admit.ErrUnknownJob) {
		return nil, ErrUnknownJob
	}
	if err != nil {
		return nil, err
	}
	return q.view(v, true), nil
}

// stop refuses new jobs and ends Run's context, so admit cancels the
// running job and every queued one with CancelShutdown; it does not wait
// (wait).
func (q *jobQueue) stop() {
	q.stopMu.Lock()
	q.stopped = true
	q.stopMu.Unlock()
	q.endRun()
}

// wait returns once Run has returned, which it does after every view
// queued so far has reached OnJobChanged. Call it after stop.
func (q *jobQueue) wait() { q.wg.Wait() }

func (q *jobQueue) view(v admit.View[*job], withTail bool) *Job {
	j := v.Job
	out := &Job{
		ID:          string(v.ID),
		Kind:        j.kind,
		Names:       append([]string{}, j.names...),
		State:       jobStates[v.State],
		CancelCause: cancelCauses[v.Cause],
		CreatedAt:   unixMilli(v.QueuedAt),
		StartedAt:   unixMilli(v.StartedAt),
		EndedAt:     unixMilli(v.EndedAt),
	}
	switch {
	case v.State == admit.Cancelled && !v.StartedAt.IsZero():
		out.Error = "cancelled"
	case v.State == admit.Failed && verdict.Is(v.Err, admit.ErrTimeout):
		out.Error = fmt.Sprintf("timed out after %s", jobTimeout)
	case v.State == admit.Failed:
		out.Error, out.failure = storedError(v.Err), v.Err
	}
	if rl, ok := ForgeRateLimitOf(out.failure); ok {
		out.ErrorCode, out.RateLimit = ErrorCodeForgeRateLimited, &rl
	} else if verdict.Is(out.failure, ErrDpkgInterrupted) {
		out.ErrorCode = ErrorCodeDpkgInterrupted
	} else if verdict.Is(out.failure, ErrAptUnavailable) {
		out.ErrorCode = ErrorCodeAptUnavailable
	}
	if withTail && v.State != admit.Queued { // a queued view has no output yet
		q.mu.Lock()
		out.OutputTail = j.tail()
		q.mu.Unlock()
	}
	return out
}

func (q *jobQueue) moved(v admit.View[*job]) {
	if v.State == admit.Running {
		defer v.Job.showOnce.Do(func() { close(v.Job.shown) })
	}
	jv := q.view(v, false)
	if !v.StartedAt.IsZero() {
		switch {
		case v.State == admit.Cancelled:
			q.log.Info("tools.job.cancelled", "detail", "A job was stopped.", "job_id", jv.ID, "kind", jv.Kind, "cause", jv.CancelCause.String())
		case v.State == admit.Failed && verdict.Is(v.Err, admit.ErrTimeout):
			q.log.Warn("tools.job.timed_out", "detail", "A job took too long and was ended.", "job_id", jv.ID, "kind", jv.Kind)
		case v.State == admit.Failed:
			reason := loggedReason(v.Err)
			cause, sentence := loggedCall(v.Err)
			if reason == "" {
				reason = cmp.Or(sentence, "not shown in the log, the job's entry has it")
			}
			attrs := []any{"detail", "A job failed, and its entry in the list of jobs says why.", "job_id", jv.ID, "kind", jv.Kind, "reason", reason}
			if cause != "" {
				attrs = append(attrs, "cause", cause)
			}
			q.log.Warn("tools.job.failed", attrs...)
		}
	}
	if q.onChanged != nil {
		q.callApp("OnJobChanged", func() { q.onChanged(jv) })
	}
}

// callApp runs a callback of the app. A panic in it costs that one call: the
// job goes on, and the log says which callback it was.
func (q *jobQueue) callApp(name string, call func()) {
	defer func() {
		if v := recover(); v != nil {
			// The app's log handler can panic as well.
			defer func() { _ = recover() }()
			q.log.LogAttrs(context.Background(), slog.LevelError, "tools.callback.panicked",
				append([]slog.Attr{slog.String("detail", "A function of the app failed while the tools called it, and the tools go on."), slog.String("callback", name)}, slogx.PanicAttrs(v)...)...)
		}
	}()
	call()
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

func (q *jobQueue) runOne(ctx context.Context, id admit.ID, j *job) error {
	j.id = id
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
		q.callApp("OnJobOutput", func() { q.onOutput(string(id), lines) })
	}
	done := make(chan struct{})
	// flushed closes after the ticker goroutine's FINAL flush() returns.
	// runOne waits on it before it returns, and admit ends the job only
	// after that, or a consumer could see tool_job_output arrive after
	// tool_job_changed said the job was done.
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		<-j.shown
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
	return err
}
