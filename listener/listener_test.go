package listener

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// fakeSession is an in-memory stand-in for the official scale-set session
// (*scaleset.MessageSessionClient). It feeds a scripted sequence of messages
// to the listener's long-poll loop and records the demand (maxCapacity) the
// listener reports back, plus the messages it acked and whether it was closed
// -- so the tests can assert the loop without any GitHub round-trip. The real
// client satisfies the same Session interface (proven by the compile-time
// assertion in listener.go), so the listener cannot tell them apart.
type fakeSession struct {
	metadata       scaleset.RunnerScaleSetSession
	mu             sync.Mutex
	messages       []*scaleset.RunnerScaleSetMessage // scripted, drained front-to-back
	beforePoll     func(lastMessageID int)
	afterDelete    func()
	onAcquire      func(context.Context) error
	acquireCtx     []error
	checkContext   bool
	getErr         error              // returned once messages are drained (a real transport error)
	cancel         context.CancelFunc // if set, called when messages drain to end the loop via ctx
	idleGate       <-chan struct{}    // if set, drained polls wait for it, then return empty messages until ctx ends (#192)
	polledAfter    []int              // lastMessageID passed to each GetMessage
	protocol       []string           // acquire and ack calls in order
	closeErr       error
	closeCtxErr    error     // context state when Close was called
	reportedCap    []int     // maxCapacity passed to each GetMessage
	deletedIDs     []int     // messageIDs acked via DeleteMessage
	acquiredReqIDs [][]int64 // requestIDs passed to each AcquireJobs
	closed         bool      // Close was called (teardown)
}

func (f *fakeSession) GetMessage(ctx context.Context, lastMessageID int, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	if f.beforePoll != nil {
		f.beforePoll(lastMessageID)
	}
	f.mu.Lock()
	f.polledAfter = append(f.polledAfter, lastMessageID)
	f.reportedCap = append(f.reportedCap, maxCapacity)
	f.mu.Unlock()
	if len(f.messages) == 0 && f.idleGate != nil {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("failed to get next message: %w", ctx.Err())
		case <-f.idleGate:
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("failed to get next message: %w", ctx.Err())
		case <-time.After(5 * time.Millisecond):
			return nil, nil
		}
	}
	if len(f.messages) == 0 {
		// A genuine transport error ends the loop with that error.
		if f.getErr != nil {
			return nil, f.getErr
		}
		// Otherwise the scripted run is done: cancel the context (as a real
		// shutdown/SIGTERM would) so the loop terminates the only sanctioned
		// way -- via ctx -- and surface the resulting context error.
		if f.cancel != nil {
			f.cancel()
		}
		return nil, fmt.Errorf("failed to get next message: %w", ctx.Err())
	}
	msg := f.messages[0]
	f.messages = f.messages[1:]
	return msg, nil
}

func (f *fakeSession) AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error) {
	f.protocol = append(f.protocol, "acquire")
	f.acquiredReqIDs = append(f.acquiredReqIDs, slices.Clone(requestIDs))
	err := ctx.Err()
	f.acquireCtx = append(f.acquireCtx, err)
	if f.checkContext && err != nil {
		return nil, err
	}
	if f.onAcquire != nil {
		return requestIDs, f.onAcquire(ctx)
	}
	return requestIDs, nil
}

func (f *fakeSession) DeleteMessage(_ context.Context, messageID int) error {
	f.mu.Lock()
	f.protocol = append(f.protocol, fmt.Sprintf("ack %d", messageID))
	f.deletedIDs = append(f.deletedIDs, messageID)
	f.mu.Unlock()
	if f.afterDelete != nil {
		f.afterDelete()
	}
	return nil
}

// ackedIDs returns the messageIDs acked so far, race-free.
func (f *fakeSession) ackedIDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.deletedIDs...)
}

func (f *fakeSession) Session() scaleset.RunnerScaleSetSession {
	return f.metadata
}

func (f *fakeSession) Close(ctx context.Context) error {
	f.closed = true
	f.closeCtxErr = ctx.Err()
	return f.closeErr
}

// recordingMinter is a mock of the JIT minter seam (the production
// implementation calls the scale-set client's GenerateJitRunnerConfig). It
// returns a scripted encoded config per job name and records every mint call so
// a test can assert the assigned job was minted with the expected name.
type recordingMinter struct {
	config   string // encoded JIT config to return
	onMint   func(context.Context, string) error
	gotNames []string // job names passed to Mint
}

func (m *recordingMinter) Mint(ctx context.Context, name string, _ []string, _ string) (string, error) {
	m.gotNames = append(m.gotNames, name)
	if m.onMint != nil {
		if err := m.onMint(ctx, name); err != nil {
			return "", err
		}
	}
	return m.config, nil
}

// recordingProvisioner is a mock of the per-job container provisioner glue.
// It records every job it was asked to provision (so a test can assert an
// ASSIGNED job triggered the shell-out, and with which JIT config), and can be
// told to fail to exercise the error path.
type recordingProvisioner struct {
	mu      sync.Mutex
	jobs    []ProvisionRequest
	failOn  string        // RequestID-bearing JobID to fail; "" never fails
	failErr error         // returned by every Provision when set
	started chan struct{} // if set, closed/signalled when Provision begins
	block   chan struct{} // if set, Provision blocks until this is closed
}

func (r *recordingProvisioner) Provision(_ context.Context, req ProvisionRequest) error {
	r.mu.Lock()
	r.jobs = append(r.jobs, req)
	r.mu.Unlock()
	if r.started != nil {
		r.started <- struct{}{}
	}
	if r.block != nil {
		<-r.block
	}
	// failOn scopes the failure to a single JobID; empty failOn means every
	// job fails when failErr is set.
	if r.failErr != nil && (r.failOn == "" || r.failOn == req.JobID) {
		return r.failErr
	}
	return nil
}

// jobCount returns how many jobs have been provisioned so far, race-free.
func (r *recordingProvisioner) jobCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.jobs)
}

func assigned(requestID int64, jobID string, labels ...string) *scaleset.JobAssigned {
	ja := &scaleset.JobAssigned{}
	ja.RunnerRequestID = requestID
	ja.JobID = jobID
	ja.RequestLabels = labels
	return ja
}

func msgWithAssigned(id int, totalAssigned int, jobs ...*scaleset.JobAssigned) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{
		MessageID:           id,
		Statistics:          &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: totalAssigned},
		JobAssignedMessages: jobs,
	}
}

func TestListenAcquiresAvailableJobsAndProvisionsAssignment(t *testing.T) {
	for _, requestID := range []int64{0, 99} {
		t.Run(fmt.Sprintf("assigned request ID %d", requestID), func(t *testing.T) {
			stop := errors.New("end of scripted messages")
			const jobID = "assigned-job"
			sess := &fakeSession{
				messages: []*scaleset.RunnerScaleSetMessage{
					{
						MessageID:  17,
						Statistics: &scaleset.RunnerScaleSetStatistic{},
						JobAvailableMessages: []*scaleset.JobAvailable{
							{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 41}},
							{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 82}},
						},
					},
					msgWithAssigned(29, 1, assigned(requestID, jobID, "gpu")),
				},
				getErr: stop,
			}
			minter := &recordingMinter{config: "encoded-jit"}
			prov := &recordingProvisioner{}
			l := New(sess, minter, prov, Config{Image: "runner-image", MaxRunners: 2})

			if err := l.Listen(context.Background()); !errors.Is(err, stop) {
				t.Fatalf("Listen returned %v, want %v", err, stop)
			}
			if len(sess.acquiredReqIDs) != 1 || !slices.Equal(sess.acquiredReqIDs[0], []int64{41, 82}) {
				t.Errorf("AcquireJobs batches = %v, want [[41 82]] from availability only", sess.acquiredReqIDs)
			}
			if want := []string{"ack 17", "acquire", "ack 29"}; !slices.Equal(sess.protocol, want) {
				t.Errorf("broker calls = %v, want %v", sess.protocol, want)
			}
			if want := []int{0, 17, 29}; !slices.Equal(sess.polledAfter, want) {
				t.Errorf("poll cursors = %v, want %v", sess.polledAfter, want)
			}
			if len(minter.gotNames) != 1 {
				t.Errorf("JIT mint calls = %v, want one", minter.gotNames)
			}
			if len(prov.jobs) != 1 {
				t.Fatalf("provision calls = %d, want one", len(prov.jobs))
			}
			if got := prov.jobs[0]; got.JobID != jobID || got.EncodedJITConfig != "encoded-jit" || got.Image != "runner-image" {
				t.Errorf("provision request = %+v, want assignment %q with minted config and configured image", got, jobID)
			}
		})
	}
}

// An ASSIGNED job must shell out to the per-job container provisioner, and the
// JIT config that the listener minted for that job must be handed through.
func TestAssignedJobTriggersProvisioner(t *testing.T) {
	const socket = "/var/run/docker.sock"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(42, "job-abc", "gpu")),
		},
		cancel: cancel,
	}
	prov := &recordingProvisioner{}
	minter := &recordingMinter{config: "ENCODED-JIT-job-abc"}
	l := New(sess, minter, prov, Config{
		Image:        "ghcr.io/acme/runner:latest",
		Devices:      []string{"/dev/nvidia0", "/dev/nvidiactl"},
		Runtime:      "nvidia",
		DockerSocket: socket,
	})

	if err := l.Listen(ctx); err != nil {
		t.Fatalf("Listen returned unexpected error: %v", err)
	}
	if len(prov.jobs) != 1 {
		t.Fatalf("expected exactly 1 provisioned job, got %d", len(prov.jobs))
	}
	got := prov.jobs[0]
	if got.JobID != "job-abc" {
		t.Errorf("provisioned wrong job: got %q want %q", got.JobID, "job-abc")
	}
	// The config handed to the provisioner must be the one the minter produced
	// for this job -- proving the Go-client JIT mint is wired through, not a
	// placeholder.
	if got.EncodedJITConfig != "ENCODED-JIT-job-abc" {
		t.Errorf("provisioner got wrong JIT config: got %q want the minted %q", got.EncodedJITConfig, "ENCODED-JIT-job-abc")
	}
	if len(minter.gotNames) != 1 {
		t.Errorf("expected exactly 1 mint call, got %d", len(minter.gotNames))
	}
	if got.Image != "ghcr.io/acme/runner:latest" {
		t.Errorf("provisioner got wrong image: %q", got.Image)
	}
	// The widened shell-out contract (#117): the type's precise device list
	// flows from Config into every ProvisionRequest, so the bash provisioner can
	// pass exactly these as --device.
	if len(got.Devices) != 2 || got.Devices[0] != "/dev/nvidia0" || got.Devices[1] != "/dev/nvidiactl" {
		t.Errorf("provisioner got wrong devices: %v", got.Devices)
	}
	// The type's container runtime shim flows through the same way, so the bash
	// provisioner can add --runtime to the container run.
	if got.Runtime != "nvidia" {
		t.Errorf("provisioner got wrong runtime: %q", got.Runtime)
	}
	if got.DockerSocket != socket {
		t.Errorf("provisioner got DockerSocket = %q, want %q", got.DockerSocket, socket)
	}
}

// Each processed message must be acked (DeleteMessage) so the long-poll does
// not redeliver it -- the at-least-once message protocol the client expects.
func TestProcessedMessageIsAcked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(7, 1, assigned(1, "j1")),
		},
		cancel: cancel,
	}
	prov := &recordingProvisioner{}
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{Image: "img"})

	_ = l.Listen(ctx)

	if len(sess.deletedIDs) != 1 || sess.deletedIDs[0] != 7 {
		t.Errorf("expected message 7 to be acked, got %v", sess.deletedIDs)
	}
}

// The envelope must already be acknowledged while the assigned job is running.
func TestMessageAckedBeforeJobFinishes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(9, 1, assigned(1, "slow-job")),
		},
		cancel: cancel,
	}
	prov := &recordingProvisioner{
		started: make(chan struct{}, 1),
		block:   make(chan struct{}),
	}
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{Image: "img"})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Wait until the (blocking) provisioner has begun the long job.
	select {
	case <-prov.started:
	case <-time.After(2 * time.Second):
		t.Fatal("provisioner never started")
	}

	// While the job is STILL blocked, the message must already be acked.
	acked := false
	for i := 0; i < 100; i++ {
		if len(sess.ackedIDs()) == 1 {
			acked = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !acked {
		t.Fatal("message was not acked while the job was still running (ack waits for job to finish)")
	}
	if got := sess.ackedIDs(); got[0] != 9 {
		t.Errorf("acked wrong message: got %v want [9]", got)
	}

	// Let the slow job finish and the loop wind down.
	close(prov.block)
	cancel()
	<-done
}

// A failing provisioner (a job's container exits non-zero) is a PER-JOB
// outcome: it must be logged and the loop must continue, NOT returned and NOT
// close the session. A later message must still be processed -- proving the
// failure did not tear the session down.
func TestProvisionerErrorIsIsolatedLoopContinues(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, "boom")),  // this job fails
			msgWithAssigned(2, 1, assigned(2, "after")), // must still be processed
		},
		cancel: cancel,
	}
	wantErr := errors.New("container exited 1")
	prov := &recordingProvisioner{failErr: wantErr, failOn: "boom"}
	var loggedJobErrs []error
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{
		Image:    "img",
		OnJobErr: func(_ ProvisionRequest, err error) { loggedJobErrs = append(loggedJobErrs, err) },
	})

	sess.beforePoll = func(lastMessageID int) {
		if lastMessageID == 1 {
			l.wg.Wait() // The failed runner has exited before the next demand snapshot.
		}
	}

	err := l.Listen(ctx)

	// The loop ends ONLY via ctx cancellation -- the per-job failure must not
	// have been returned.
	if err != nil {
		t.Errorf("per-job failure must not end the loop; clean shutdown returned %v", err)
	}
	// Both messages were processed -- the loop continued past the failed job.
	if prov.jobCount() != 2 {
		t.Errorf("expected the loop to continue and provision the 2nd job, got %d provisions", prov.jobCount())
	}
	// The failure was logged as a per-job outcome.
	if len(loggedJobErrs) != 1 || !errors.Is(loggedJobErrs[0], wantErr) {
		t.Errorf("expected the per-job failure to be logged once, got %v", loggedJobErrs)
	}
	// Both envelopes are acknowledged despite the provisioning failure.
	if got := sess.ackedIDs(); len(got) != 2 {
		t.Errorf("expected both messages acked, got %v", got)
	}
}

// The loop terminates ONLY via context cancellation (no string sentinel), and
// that teardown path must still close the session.
func TestContextCancellationEndsLoopAndTearsDownSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{messages: nil, cancel: cancel}
	prov := &recordingProvisioner{}
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{Image: "img"})

	err := l.Listen(ctx)
	if err != nil {
		t.Errorf("Listen returned %v on clean shutdown, want nil", err)
	}
	if !sess.closed {
		t.Error("expected the session to be torn down (Close) on ctx cancellation")
	}
	if sess.closeCtxErr != nil {
		t.Errorf("Close received a cancelled context: %v", sess.closeCtxErr)
	}
}

func TestCloseErrorSurfacesOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	wantErr := errors.New("close failed")
	sess := &fakeSession{closeErr: wantErr}
	l := New(sess, &recordingMinter{}, &recordingProvisioner{}, Config{})

	if err := l.Listen(ctx); !errors.Is(err, wantErr) {
		t.Fatalf("Listen returned %v, want %v", err, wantErr)
	}
}

func TestAcquireFiltersInvalidAvailableIDs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	invalid := []*scaleset.JobAvailable{
		nil,
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 0}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: -1}},
	}
	mixed := append(slices.Clone(invalid), &scaleset.JobAvailable{
		JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 42},
	})
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			{MessageID: 1, JobAvailableMessages: invalid},
			{MessageID: 2, JobAvailableMessages: mixed},
		},
		cancel: cancel,
	}
	l := New(sess, &recordingMinter{}, &recordingProvisioner{}, Config{})

	if err := l.Listen(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sess.acquiredReqIDs) != 1 || !slices.Equal(sess.acquiredReqIDs[0], []int64{42}) {
		t.Errorf("AcquireJobs batches = %v, want [[42]]", sess.acquiredReqIDs)
	}
}

// A non-context GetMessage error (a genuine transport/session failure) is
// FATAL: it must be returned from the loop, not swallowed, and the session is
// still torn down.
func TestTransportErrorIsFatal(t *testing.T) {
	wantErr := errors.New("transport boom")
	sess := &fakeSession{messages: nil, getErr: wantErr}
	prov := &recordingProvisioner{}
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{Image: "img"})

	err := l.Listen(context.Background())
	if !errors.Is(err, wantErr) {
		t.Errorf("expected the transport error to surface, got %v", err)
	}
	if !sess.closed {
		t.Error("expected the session to be torn down (Close) on a transport error")
	}
}

// A message that carries an available-but-not-assigned job (no JobAssigned
// entries) must NOT shell out -- only ASSIGNED jobs get a container, since
// only those are ours to run. Guards against over-provisioning on availability.
func TestAvailableButUnassignedDoesNotProvision(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 0 /* no assigned jobs */),
		},
		cancel: cancel,
	}
	prov := &recordingProvisioner{}
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{Image: "img"})

	_ = l.Listen(ctx)

	if len(prov.jobs) != 0 {
		t.Errorf("expected no provisioning for an unassigned message, got %d", len(prov.jobs))
	}
}

// The real scale-set client must satisfy the Session interface, so the
// production wiring can hand a *scaleset.MessageSessionClient straight in. A
// compile-time assertion lives in listener.go; this test documents the intent.
func TestRealClientSatisfiesSession(t *testing.T) {
	var _ Session = (*scaleset.MessageSessionClient)(nil)
}

// --- #105 reaper wiring (startup + periodic) ----------------------------------

// recordingReaper records every sweep, with the tracked job ids it was handed,
// so a test can prove the listener sweeps on startup and on its interval.
type recordingReaper struct {
	mu     sync.Mutex
	sweeps [][]string
}

func (r *recordingReaper) Reap(_ context.Context, tracked []string) error {
	r.mu.Lock()
	r.sweeps = append(r.sweeps, append([]string(nil), tracked...))
	r.mu.Unlock()
	return nil
}

func (r *recordingReaper) sweepCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sweeps)
}

// The listener must sweep orphans ON STARTUP (#105): before/around the first
// poll, the reaper runs at least once so a crash's leftovers are cleared.
func TestReaperSweepsOnStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{messages: nil, cancel: cancel}
	reaper := &recordingReaper{}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{},
		Config{Image: "img", Reaper: reaper})

	_ = l.Listen(ctx)

	if reaper.sweepCount() < 1 {
		t.Fatalf("expected at least one startup sweep, got %d", reaper.sweepCount())
	}
}

// The listener must sweep orphans PERIODICALLY (#105): with a short interval and
// a loop kept alive by a blocking provisioner, the reaper fires more than once.
func TestReaperSweepsPeriodically(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A provisioner that blocks the one job keeps the loop running long enough
	// for several reaper ticks.
	probe := &concurrencyProbe{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	sess := &fakeSession{
		// One assigned job, then the fake blocks on GetMessage (no cancel) so the
		// loop stays alive while the reaper ticks.
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, "held")),
		},
		// no cancel: GetMessage returns ctx.Err() only once ctx is cancelled.
	}
	reaper := &recordingReaper{}
	l := New(sess, &recordingMinter{config: "jit"}, probe,
		Config{Image: "img", Reaper: reaper, ReapInterval: 20 * time.Millisecond})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Wait for several reaper ticks to accumulate.
	deadline := time.After(2 * time.Second)
	for reaper.sweepCount() < 3 {
		select {
		case <-deadline:
			t.Fatalf("expected >=3 periodic sweeps, got %d", reaper.sweepCount())
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(probe.release)
	cancel()
	<-done
}

// --- #103 auto-size pool from device count ------------------------------------

// stubDetector is an injectable host-capacity detector: it returns a scripted
// device count (and optional error) so pool auto-sizing can be unit-tested
// without real hardware.
type stubDetector struct {
	count int
	err   error
}

func (s stubDetector) DetectDevices() (int, error) { return s.count, s.err }

// The pool bound must be DERIVED from the detected device count when a detector
// is supplied and no explicit MaxRunners overrides it. A stub reporting 4
// devices yields a bound of 4 -- proven by offering the full bound on the first
// poll and capping concurrency at 4.
func TestPoolBoundDerivedFromDeviceCount(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{messages: nil, cancel: cancel}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{},
		Config{Image: "img", DeviceDetector: stubDetector{count: 4}})

	_ = l.Listen(ctx)

	if len(sess.reportedCap) < 1 {
		t.Fatal("no GetMessage call recorded")
	}
	if sess.reportedCap[0] != 4 {
		t.Errorf("auto-sized bound: first poll offered %d, want 4 (detected devices)", sess.reportedCap[0])
	}
}

// An explicit MaxRunners must OVERRIDE detection (operator override wins over
// auto-sizing).
func TestExplicitMaxRunnersOverridesDetection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{messages: nil, cancel: cancel}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{},
		Config{Image: "img", MaxRunners: 2, DeviceDetector: stubDetector{count: 8}})

	_ = l.Listen(ctx)

	if sess.reportedCap[0] != 2 {
		t.Errorf("explicit MaxRunners must override detection: got %d want 2", sess.reportedCap[0])
	}
}

// When detection is unavailable (errors) and no MaxRunners is set, the bound
// falls back to the sane default rather than zero/unbounded.
func TestDetectionFailureFallsBackToDefault(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{messages: nil, cancel: cancel}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{},
		Config{Image: "img", DeviceDetector: stubDetector{err: errors.New("no devices")}})

	_ = l.Listen(ctx)

	if sess.reportedCap[0] != defaultPoolBound {
		t.Errorf("detection failure: bound %d, want defaultPoolBound %d", sess.reportedCap[0], defaultPoolBound)
	}
}

// A detector reporting zero devices (or a negative count) also falls back to
// the default -- a bound of zero would offer no capacity and never run a job.
func TestZeroDeviceCountFallsBackToDefault(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{messages: nil, cancel: cancel}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{},
		Config{Image: "img", DeviceDetector: stubDetector{count: 0}})

	_ = l.Listen(ctx)

	if sess.reportedCap[0] != defaultPoolBound {
		t.Errorf("zero device count: bound %d, want defaultPoolBound %d", sess.reportedCap[0], defaultPoolBound)
	}
}

func TestGetMessageAdvertisesResolvedBound(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		want int
		jobs int
	}{
		{name: "bound one", cfg: Config{MaxRunners: 1}, want: 1, jobs: 1},
		{name: "bound three", cfg: Config{MaxRunners: 3}, want: 3, jobs: 2},
		{
			name: "reactive",
			cfg: Config{HostProbe: stubProbe{res: HostResources{
				Free: map[Resource]float64{ResourceCPU: 0.30, ResourceMem: 1.0}, Cores: 8, MemGB: 64,
			}}, Reserve: 10},
			want: runtime.NumCPU(),
			jobs: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jobs := make([]*scaleset.JobAssigned, tc.jobs)
			for i := range jobs {
				jobs[i] = assigned(int64(i+1), fmt.Sprintf("held-%d", i+1))
			}
			stop := errors.New("end of scripted messages")
			sess := &fakeSession{
				messages: []*scaleset.RunnerScaleSetMessage{msgWithAssigned(1, tc.jobs, jobs...)},
				getErr:   stop,
			}
			release := make(chan struct{})
			var releaseOnce sync.Once
			prov := &recordingProvisioner{block: release}
			l := New(sess, &recordingMinter{config: "jit"}, prov, tc.cfg)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			context.AfterFunc(ctx, func() { releaseOnce.Do(func() { close(release) }) })
			sess.beforePoll = func(lastMessageID int) {
				if lastMessageID == 1 {
					if got := l.inFlight.Load(); got != int64(tc.jobs) {
						t.Errorf("in flight at second poll = %d, want %d", got, tc.jobs)
					}
					releaseOnce.Do(func() { close(release) })
				}
			}

			if err := l.Listen(ctx); !errors.Is(err, stop) {
				t.Fatalf("Listen returned %v, want %v", err, stop)
			}
			if want := []int{tc.want, tc.want}; !slices.Equal(sess.reportedCap, want) {
				t.Errorf("GetMessage maxCapacity = %v, want %v", sess.reportedCap, want)
			}
		})
	}
}

func TestListenReconcilesAssignedJobStatistics(t *testing.T) {
	for _, tc := range []struct {
		name       string
		initial    int
		messages   []*scaleset.RunnerScaleSetMessage
		wantAtPoll []int
	}{
		{
			name:    "startup and matching assignment",
			initial: 2,
			messages: []*scaleset.RunnerScaleSetMessage{
				msgWithAssigned(1, 2, assigned(41, "already-covered")),
			},
			wantAtPoll: []int{2, 2},
		},
		{
			name:       "startup capped at bound",
			initial:    9,
			wantAtPoll: []int{3},
		},
		{
			name: "message shortfall capped at bound",
			messages: []*scaleset.RunnerScaleSetMessage{
				msgWithAssigned(1, 0),
				msgWithAssigned(2, 1, assigned(42, "held")),
				msgWithAssigned(3, 2),
				msgWithAssigned(4, 9),
			},
			wantAtPoll: []int{0, 0, 1, 2, 3},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop := errors.New("end of scripted messages")
			sess := &fakeSession{
				metadata: scaleset.RunnerScaleSetSession{
					Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: tc.initial},
				},
				messages: tc.messages,
				getErr:   stop,
			}
			release := make(chan struct{})
			var releaseOnce sync.Once
			prov := &recordingProvisioner{block: release}
			minter := &recordingMinter{config: "jit"}
			l := New(sess, minter, prov, Config{MaxRunners: 3})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			context.AfterFunc(ctx, func() { releaseOnce.Do(func() { close(release) }) })
			var atPoll []int
			sess.beforePoll = func(int) {
				atPoll = append(atPoll, int(l.inFlight.Load()))
				if len(atPoll) == len(tc.wantAtPoll) {
					releaseOnce.Do(func() { close(release) })
				}
			}

			if err := l.Listen(ctx); !errors.Is(err, stop) {
				t.Fatalf("Listen returned %v, want %v", err, stop)
			}
			if !slices.Equal(atPoll, tc.wantAtPoll) {
				t.Errorf("runners in flight at each poll = %v, want %v", atPoll, tc.wantAtPoll)
			}
			want := tc.wantAtPoll[len(tc.wantAtPoll)-1]
			if got := len(minter.gotNames); got != want {
				t.Errorf("JIT mint calls = %d, want %d", got, want)
			}
			if got := prov.jobCount(); got != want {
				t.Errorf("provision calls = %d, want %d", got, want)
			}
		})
	}
}

func TestListenNilPollReconcilesLatestStatistics(t *testing.T) {
	stop := errors.New("end of scripted messages")
	sess := &fakeSession{
		metadata: scaleset.RunnerScaleSetSession{
			Statistics: &scaleset.RunnerScaleSetStatistic{},
		},
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(41, "exited-runner")),
			nil,
		},
		getErr: stop,
	}
	minter := &recordingMinter{config: "jit"}
	prov := &recordingProvisioner{}
	l := New(sess, minter, prov, Config{MaxRunners: 1})
	sess.beforePoll = func(lastMessageID int) {
		if lastMessageID == 1 {
			// The ephemeral provisioner has returned before each subsequent
			// poll responds, so nil must retry the last known desired count.
			l.wg.Wait()
		}
	}

	if err := l.Listen(context.Background()); !errors.Is(err, stop) {
		t.Fatalf("Listen returned %v, want %v", err, stop)
	}
	if got := len(minter.gotNames); got != 2 {
		t.Errorf("JIT mint calls = %d, want 2 (initial runner and nil-poll replacement)", got)
	}
	if got := prov.jobCount(); got != 2 {
		t.Errorf("provision calls = %d, want 2", got)
	}
	if want := []int{1}; !slices.Equal(sess.deletedIDs, want) {
		t.Errorf("acknowledged IDs = %v, want %v", sess.deletedIDs, want)
	}
}

// Capacity arithmetic: never negative, never above the bound, regardless of
// in-flight count. A pure unit check on the helper.
func TestCapacityClampedToPoolBound(t *testing.T) {
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{}, Config{MaxRunners: 4})
	cases := []struct {
		inflight, want int
	}{
		{0, 4},
		{1, 3},
		{4, 0},
		{5, 0}, // over-subscribed -> clamp at 0, never negative
	}
	for _, c := range cases {
		if got := l.capacityFor(c.inflight); got != c.want {
			t.Errorf("capacityFor(%d) = %d, want %d", c.inflight, got, c.want)
		}
	}
}

// --- #101 bounded worker pool -------------------------------------------------

// concurrencyProbe is a provisioner that records the peak number of jobs
// running at the same time, so a test can prove jobs run concurrently AND that
// the concurrency never exceeds the pool bound. Each Provision bumps a live
// counter on entry, records the peak, blocks until released, then decrements.
type concurrencyProbe struct {
	mu      sync.Mutex
	live    int           // jobs currently inside Provision
	peak    int           // max live ever observed
	done    int           // jobs that completed
	started chan struct{} // signalled (buffered) each time a Provision begins
	release chan struct{} // Provision blocks until this is closed
}

func (p *concurrencyProbe) Provision(_ context.Context, _ ProvisionRequest) error {
	p.mu.Lock()
	p.live++
	if p.live > p.peak {
		p.peak = p.live
	}
	p.mu.Unlock()
	if p.started != nil {
		p.started <- struct{}{}
	}
	if p.release != nil {
		<-p.release
	}
	p.mu.Lock()
	p.live--
	p.done++
	p.mu.Unlock()
	return nil
}

func (p *concurrencyProbe) peakLive() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.peak
}

func (p *concurrencyProbe) doneCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// The listen loop must NOT block on a single job for its whole duration: while
// a slow job is mid-provision, the loop must keep long-polling and dispatch the
// next message's job. A blocking probe holds the first job; the second message
// must still be delivered and its job dispatched before the first finishes.
func TestLoopKeepsPollingWhileJobsRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, "slow-1")),
			msgWithAssigned(2, 2, assigned(2, "slow-2")),
		},
		cancel: cancel,
	}
	probe := &concurrencyProbe{
		started: make(chan struct{}, 2),
		release: make(chan struct{}),
	}
	l := New(sess, &recordingMinter{config: "jit"}, probe, Config{Image: "img", MaxRunners: 4})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Both jobs must START before either is released -- proving the loop did not
	// block on slow-1 before dispatching slow-2.
	for i := 0; i < 2; i++ {
		select {
		case <-probe.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 2 jobs started; the loop blocked on an in-flight job", i)
		}
	}
	if got := probe.peakLive(); got < 2 {
		t.Fatalf("expected >=2 jobs running concurrently, peak was %d", got)
	}

	close(probe.release)
	cancel()
	<-done
}

// The pool must be BOUNDED: with a bound of 2 and three jobs offered at once,
// no more than 2 run simultaneously. The third is outside the capped target.
func TestPoolBoundCapsConcurrency(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 3,
				assigned(1, "a"), assigned(2, "b"), assigned(3, "c")),
		},
		cancel: cancel,
	}
	probe := &concurrencyProbe{
		started: make(chan struct{}, 3),
		release: make(chan struct{}),
	}
	l := New(sess, &recordingMinter{config: "jit"}, probe, Config{Image: "img", MaxRunners: 2})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Exactly 2 jobs may start while the slot-holders are blocked.
	for i := 0; i < 2; i++ {
		select {
		case <-probe.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 2 jobs started under bound=2", i)
		}
	}
	select {
	case <-probe.started:
		t.Fatal("a 3rd job started while the bound is 2 (semaphore not enforced)")
	case <-time.After(150 * time.Millisecond):
		// The third is outside the capped target.
	}
	if got := probe.peakLive(); got > 2 {
		t.Fatalf("concurrency exceeded the bound of 2: peak %d", got)
	}

	close(probe.release)
	cancel()
	<-done
}

// Clean shutdown must WAIT for in-flight jobs: when the context is cancelled
// while a job is still running, Listen must not return until that job's
// Provision has completed (no orphaned goroutines, no torn-down session under a
// running container).
func TestCleanShutdownWaitsForInFlightJobs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, "long")),
		},
		cancel: cancel,
	}
	probe := &concurrencyProbe{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	l := New(sess, &recordingMinter{config: "jit"}, probe, Config{Image: "img", MaxRunners: 2})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Wait for the job to be mid-flight, then cancel.
	select {
	case <-probe.started:
	case <-time.After(2 * time.Second):
		t.Fatal("job never started")
	}
	cancel()

	// Listen must NOT have returned yet -- the in-flight job is still blocked.
	select {
	case <-done:
		t.Fatal("Listen returned before the in-flight job finished (no drain)")
	case <-time.After(100 * time.Millisecond):
	}

	// Release the job; now Listen must wind down and the job must have completed.
	close(probe.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Listen did not return after the in-flight job finished")
	}
	if probe.doneCount() != 1 {
		t.Fatalf("expected the in-flight job to complete on drain, done=%d", probe.doneCount())
	}
	if !sess.closed {
		t.Error("session must still be torn down after the drain")
	}
}

// --- #147 tracked must be a refcount, not a presence set (canonical collision) -

// Two DISTINCT raw scale-set JobIDs that differ only by a control char
// canonicalize (canonicalJobID, #138) to the SAME key, yet start two SEPARATE
// live containers (the container NAME sanitizer in lib/runner-container.sh:83
// maps the control char to '-', so "abcd" and "ab\tcd" yield distinct names
// gha-jit-abcd vs gha-jit-ab-cd). Both jobs are therefore in-flight at once and
// each runs `track`/`defer untrack` on that one shared canonical key. If
// `tracked` is a presence SET with an unconditional delete, the FIRST sibling's
// untrack removes the shared key while the OTHER container is still running --
// trackedJobIDs() then omits the key, and the next reaper sweep rm -f's the
// live container mid-job (#105 invariant violated, cross-tenant kill). The key
// must stay tracked until the LAST live job sharing it finishes, i.e. tracking
// must be reference-counted.
func TestTrackedKeyRefcountedAcrossCanonicalCollision(t *testing.T) {
	l := New(&fakeSession{}, &recordingMinter{config: "jit"},
		&recordingProvisioner{}, Config{Image: "img"})

	// Mirror provision()'s exact path: each job is tracked under
	// canonicalJobID(rawJobID). Two raw ids, one canonical key.
	keyA := canonicalJobID("abcd")   // job A: "abcd"
	keyB := canonicalJobID("ab\tcd") // job B: control char stripped -> "abcd"
	if keyA != keyB {
		t.Fatalf("precondition: expected the two raw JobIDs to canonicalize to one key, got %q and %q", keyA, keyB)
	}

	l.track(keyA) // job A dispatched, still running
	l.track(keyB) // job B dispatched, still running (same canonical key)

	// Job B exits first and runs its deferred untrack.
	l.untrack(keyB)

	// Job A is STILL live: its canonical key must remain in the tracked set the
	// reaper is handed, or its container gets reaped mid-run.
	got := l.trackedJobIDs()
	found := false
	for _, id := range got {
		if id == keyA {
			found = true
		}
	}
	if !found {
		t.Fatalf("canonical key %q untracked while a sibling job is still live (tracked=%v); "+
			"presence-set delete is not reference-counted, so the reaper would rm -f the live container (#147)",
			keyA, got)
	}

	// And once the LAST live job (A) finishes, the key is fully released.
	l.untrack(keyA)
	if rest := l.trackedJobIDs(); len(rest) != 0 {
		t.Fatalf("expected the canonical key fully released after the last sibling finished, still tracked=%v", rest)
	}
}

// --- #138 JobID canonicalization (tracked-set vs sanitized container label) ----

// gateReaper records the tracked ids from the FIRST sweep that observes a
// non-empty tracked set (i.e. the first sweep after a job is in-flight),
// signalling so the test knows that sweep ran. Earlier startup sweeps (before
// any job is tracked) are skipped so the assertion is about the in-flight job.
type gateReaper struct {
	mu    sync.Mutex
	first []string
	fired chan struct{} // closed once the first non-empty sweep is captured
	once  sync.Once
}

func (r *gateReaper) Reap(_ context.Context, tracked []string) error {
	if len(tracked) == 0 {
		return nil // a pre-job startup sweep: nothing in-flight yet
	}
	r.once.Do(func() {
		r.mu.Lock()
		r.first = append([]string(nil), tracked...)
		r.mu.Unlock()
		close(r.fired)
	})
	return nil
}

func (r *gateReaper) firstSweep() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.first...)
}

// A JobID carrying a control char (here a TAB) must reach the reaper in the
// SAME canonical form the container's sanitized job-id label carries
// (lib/runner-container.sh runner_job_id_label = `tr -d '[:cntrl:]'`).
// Otherwise the reaper's exact-string compare (lib/runner-reaper.sh
// _runner_reaper_is_tracked) treats the live job's own container as an orphan
// and rm -f's it mid-run (#138). The Go tracked set, the script argv, and the
// resulting label must all derive from one identical sanitized string, so the
// id the reaper is handed for an IN-FLIGHT job must equal the control-char-
// stripped JobID -- never the raw one.
func TestTrackedJobIDIsSanitizedToMatchContainerLabel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const rawJobID = "job\tA"  // attacker-influenced control char
	const wantTracked = "jobA" // what runner_job_id_label strips it to (the label)

	// A provisioner that blocks the single job keeps it IN-FLIGHT (tracked)
	// across the reaper sweep.
	probe := &concurrencyProbe{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, rawJobID)),
		},
		// no cancel: the loop stays alive while the job is held and the reaper ticks.
	}
	reaper := &gateReaper{fired: make(chan struct{})}
	l := New(sess, &recordingMinter{config: "jit"}, probe,
		Config{Image: "img", Reaper: reaper, ReapInterval: 10 * time.Millisecond})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Wait for the held job to be in-flight (tracked) before the sweep matters.
	select {
	case <-probe.started:
	case <-time.After(2 * time.Second):
		t.Fatal("provisioner never started the held job")
	}

	// Wait for the reaper's first sweep while the job is held in-flight.
	select {
	case <-reaper.fired:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper never swept while the job was in-flight")
	}

	tracked := reaper.firstSweep()
	if len(tracked) != 1 {
		t.Fatalf("expected exactly 1 tracked id during the in-flight sweep, got %v", tracked)
	}
	if tracked[0] != wantTracked {
		t.Errorf("tracked id handed to reaper = %q, want %q (the sanitized job-id label); "+
			"a raw control-char key %q != the container label desyncs and the reaper reaps the live job (#138)",
			tracked[0], wantTracked, rawJobID)
	}

	// Wind the held job down so Listen can return.
	close(probe.release)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Listen did not return after the held job was released")
	}
}

func TestListenDeduplicatesInFlightRawJobID(t *testing.T) {
	const jobID, siblingID = "abcd", "ab\tcd"
	if canonicalJobID(jobID) != canonicalJobID(siblingID) {
		t.Fatal("fixture JobIDs must share a canonical key")
	}

	for _, duplicateInEnvelope := range []bool{false, true} {
		name := "later envelope"
		if duplicateInEnvelope {
			name = "same envelope"
		}
		t.Run(name, func(t *testing.T) {
			first := msgWithAssigned(1, 1, assigned(11, jobID))
			duplicate := assigned(12, jobID)
			sibling := assigned(13, siblingID)
			messages := []*scaleset.RunnerScaleSetMessage{first}
			lastBeforeRelease := 1
			if duplicateInEnvelope {
				first.Statistics.TotalAssignedJobs = 2
				first.JobAssignedMessages = append(first.JobAssignedMessages, duplicate, sibling)
			} else {
				messages = append(messages, msgWithAssigned(2, 2, duplicate, sibling))
				lastBeforeRelease = 2
			}
			messages = append(messages, msgWithAssigned(3, 1, assigned(14, jobID)))

			stop := errors.New("end of scripted messages")
			sess := &fakeSession{messages: messages, getErr: stop}
			minter := &recordingMinter{config: "jit"}
			prov := &recordingProvisioner{
				started: make(chan struct{}, 4),
				block:   make(chan struct{}),
			}
			l := New(sess, minter, prov, Config{MaxRunners: 4})
			sess.beforePoll = func(lastMessageID int) {
				if lastMessageID == 1 && !duplicateInEnvelope {
					select {
					case <-prov.started:
					case <-time.After(2 * time.Second):
						t.Error("first job did not start before its redelivery")
					}
				}
				if lastMessageID == lastBeforeRelease {
					close(prov.block)
					l.wg.Wait()
				}
			}

			if err := l.Listen(context.Background()); !errors.Is(err, stop) {
				t.Fatalf("Listen returned %v, want %v", err, stop)
			}
			if want, got := []string{jobID, siblingID, jobID}, jobsOfRunners(minter.gotNames); !slices.Equal(got, want) {
				t.Errorf("Mint names = %q, want %q", minter.gotNames, want)
			}
			var provisioned []int64
			for _, req := range prov.jobs {
				provisioned = append(provisioned, req.RequestID)
			}
			slices.Sort(provisioned)
			if want := []int64{11, 13, 14}; !slices.Equal(provisioned, want) {
				t.Errorf("provisioned request IDs = %v, want %v", provisioned, want)
			}
			if len(minter.gotNames) != len(provisioned) {
				t.Errorf("Mint called %d times for %d provisions", len(minter.gotNames), len(provisioned))
			}
		})
	}
}

func TestListenProcessesAcknowledgedEnvelopeAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	msg := msgWithAssigned(17, 2, assigned(42, "job-abc"), assigned(43, "job-def"))
	msg.JobAvailableMessages = []*scaleset.JobAvailable{
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 41}},
	}
	sess := &fakeSession{
		messages:     []*scaleset.RunnerScaleSetMessage{msg},
		afterDelete:  cancel,
		checkContext: true,
	}
	minter := &recordingMinter{config: "jit"}
	prov := &recordingProvisioner{}
	l := New(sess, minter, prov, Config{})

	if err := l.Listen(ctx); err != nil {
		t.Errorf("Listen returned %v after cancellation, want nil", err)
	}
	if got := sess.ackedIDs(); !slices.Equal(got, []int{17}) {
		t.Errorf("acknowledged envelopes = %v, want [17]", got)
	}
	if len(sess.acquiredReqIDs) != 1 || !slices.Equal(sess.acquiredReqIDs[0], []int64{41}) {
		t.Errorf("AcquireJobs batches = %v, want [[41]]", sess.acquiredReqIDs)
	}
	if !slices.Equal(sess.acquireCtx, []error{nil}) {
		t.Errorf("AcquireJobs context errors = %v, want [nil]", sess.acquireCtx)
	}
	if len(minter.gotNames) != 0 {
		t.Errorf("Mint called for undispatched assignments %q", minter.gotNames)
	}
	if got := prov.jobCount(); got != 0 {
		t.Errorf("provisioned jobs = %d, want 0", got)
	}
}

func TestListenBoundsEnvelopeRequests(t *testing.T) {
	const requestTimeout = 25 * time.Millisecond
	const testBound = 2 * time.Second
	for _, operation := range []string{"AcquireJobs", "Mint"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			requestCtx := make(chan context.Context, 1)
			stopFake := make(chan struct{})
			defer close(stopFake)
			block := func(ctx context.Context) error {
				requestCtx <- ctx
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-stopFake:
					return errors.New("test stopped waiting for request")
				}
			}

			msg := &scaleset.RunnerScaleSetMessage{MessageID: 17}
			sess := &fakeSession{
				messages: []*scaleset.RunnerScaleSetMessage{msg},
				getErr:   errors.New("end of scripted messages"),
			}
			minter := &recordingMinter{}
			if operation == "AcquireJobs" {
				msg.JobAvailableMessages = []*scaleset.JobAvailable{
					{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 41}},
				}
				sess.onAcquire = block
			} else {
				msg.Statistics = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
				msg.JobAssignedMessages = []*scaleset.JobAssigned{assigned(42, "job-abc")}
				minter.onMint = func(ctx context.Context, _ string) error { return block(ctx) }
			}

			cfg := Config{RequestTimeout: requestTimeout}

			l := New(sess, minter, &recordingProvisioner{}, cfg)
			done := make(chan error, 1)
			go func() { done <- l.Listen(ctx) }()

			select {
			case callCtx := <-requestCtx:
				deadline, ok := callCtx.Deadline()
				if !ok {
					t.Errorf("%s context has no deadline", operation)
				} else if remaining := time.Until(deadline); remaining > requestTimeout {
					t.Errorf("%s deadline is %v away, want at most %v", operation, remaining, requestTimeout)
				}
			case <-time.After(testBound):
				t.Fatalf("%s did not start", operation)
			}

			if operation == "AcquireJobs" {
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Listen returned %v, want %v", err, context.DeadlineExceeded)
				}
			case <-time.After(testBound):
				t.Errorf("Listen did not return within %v with %s blocked", testBound, operation)
			}
		})
	}
}

func TestListenReturnsMintErrorAfterDispatchingEarlierAssignment(t *testing.T) {
	mintErr := errors.New("mint failed")
	sess := &fakeSession{messages: []*scaleset.RunnerScaleSetMessage{
		msgWithAssigned(17, 3, assigned(41, "first"), assigned(42, "failed"), assigned(43, "later")),
	}}
	minter := &recordingMinter{
		config: "jit",
		onMint: func(_ context.Context, name string) error {
			if jobOfRunner(name) == "failed" {
				return mintErr
			}
			return nil
		},
	}
	prov := &recordingProvisioner{}
	l := New(sess, minter, prov, Config{MaxRunners: 3})

	if err := l.Listen(context.Background()); !errors.Is(err, mintErr) {
		t.Errorf("Listen returned %v, want %v", err, mintErr)
	}
	if got := jobsOfRunners(minter.gotNames); !slices.Equal(got, []string{"first", "failed"}) {
		t.Errorf("Mint names = %q, want [first failed]", got)
	}
	if len(prov.jobs) != 1 || prov.jobs[0].RequestID != 41 {
		t.Errorf("provisioned jobs = %+v, want only request 41", prov.jobs)
	}
	for _, name := range []string{"first", "failed", "later"} {
		if !l.reserveAssignment(name) {
			t.Errorf("assignment %q is still reserved after Listen returned", name)
			continue
		}
		l.releaseAssignment(name)
	}
}

// #192: an idle runner holds the whole reactive budget, so the next dispatch is
// denied. The message loop must still go back to GetMessage/AcquireJobs: only
// later messages can start or finish jobs and free the budget.
func TestRunKeepsPollingWhenAdmissionFull(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polledAfter3 := make(chan struct{}, 1)
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, "a")),
			msgWithAssigned(2, 2, assigned(2, "b")),
			{
				MessageID:  3,
				Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
				JobAvailableMessages: []*scaleset.JobAvailable{
					{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 77}},
				},
			},
		},
		// The poll after message 3 runs only once its acquire and dispatch are done.
		beforePoll: func(last int) {
			if last == 3 {
				select {
				case polledAfter3 <- struct{}{}:
				default:
				}
			}
		},
	}
	// Idle runner "a" stays inside Provision and keeps its charge.
	block := make(chan struct{})
	prov := &recordingProvisioner{block: block}
	mnt := &recordingMinter{config: "jit"}
	// 2-core host, 10% reserve: budget 1 core, so one 1-core runner fills it.
	l := New(sess, mnt, prov, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 2, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	select {
	case <-polledAfter3:
	case <-time.After(2 * time.Second):
		t.Fatal("message loop stalled: it never polled again after the third message while admission was full")
	}
	if got := sess.acquiredReqIDs; len(got) != 1 || len(got[0]) != 1 || got[0][0] != 77 {
		t.Errorf("acquired %v, want [[77]]", got)
	}
	if got := jobsOfRunners(mnt.gotNames); !slices.Equal(got, []string{"a"}) {
		t.Errorf("minted runners for %q, want only [a]: b must be denied while a holds the budget", got)
	}
	if got := l.committedSize().cores; got != 1 {
		t.Errorf("committed cores = %d, want 1 held by runner a", got)
	}
	// Release the blocked Provision before waiting: Listen's shutdown waits
	// for workers and Provision ignores ctx.
	cancel()
	close(block)
	<-done
}
