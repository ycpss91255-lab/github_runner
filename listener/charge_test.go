package listener

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// #192: a JIT runner is minted before GitHub says which job it will take, so it
// is charged the largest declaration among the assignments known not to have
// started, and re-attributed when JobStarted names the job it really took.

// cpuListener is a reactive listener on an 8-core host (budget 7 at reserve 10)
// whose provisioner holds every job until the returned func is called.
func cpuListener() (*Listener, func()) {
	release := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release}, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	return l, func() { close(release); l.wg.Wait() }
}

func startedMsg(runner string, labels ...string) []*scaleset.JobStarted {
	return startedAs(runner, jobOfRunner(runner), labels...)
}

// startedAs reports that runner took the job jobID, which need not be the
// assignment the runner was minted for: GitHub may hand any queued job of the
// scale set to any of its runners, so only the JIT runner name identifies the
// charge to re-attribute.
func startedAs(runner, jobID string, labels ...string) []*scaleset.JobStarted {
	js := &scaleset.JobStarted{RunnerName: runner}
	js.JobID = jobID
	js.RequestLabels = labels
	return []*scaleset.JobStarted{js}
}

func TestRunnerChargedLargestKnownDeclaration(t *testing.T) {
	l, stop := cpuListener()
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	jobs := []*scaleset.JobAssigned{assigned(1, "small", "cpu-cores-1"), assigned(2, "big", "cpu-cores-4")}
	if err := l.reconcile(context.Background(), stats, jobs); err != nil {
		t.Fatal(err)
	}
	if got := l.committedSize(); got.cores != 4 || got.gb != 16 {
		t.Errorf("committed = %+v, want 4 cores 16 GiB (largest known declaration)", got)
	}
	stop()
	if got := l.committedSize(); got != (jobSize{}) {
		t.Errorf("committed after exit = %+v, want 0", got)
	}
}

func TestRunnerChargedDefaultWithoutAssignment(t *testing.T) {
	l, stop := cpuListener()
	if err := l.reconcile(context.Background(), &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if got := l.committedSize(); got != defaultJob {
		t.Errorf("committed = %+v, want the default job %+v", got, defaultJob)
	}
	stop()
}

// A known assignment is retained after the round it arrived in, so a later
// round (an empty poll) still sizes its runner by it.
func TestKnownAssignmentRetainedAcrossRounds(t *testing.T) {
	l, stop := cpuListener()
	ctx := context.Background()
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0}, []*scaleset.JobAssigned{assigned(1, "big", "cpu-cores-4")}); err != nil {
		t.Fatal(err)
	}
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if got := l.committedSize(); got.cores != 4 {
		t.Errorf("committed cores = %d, want 4 from the retained assignment", got.cores)
	}
	stop()
}

func TestJobStartedReattributesCharge(t *testing.T) {
	l, stop := cpuListener()
	jobs := []*scaleset.JobAssigned{assigned(1, "big", "cpu-cores-4"), assigned(2, "small", "cpu-cores-1")}
	if err := l.reconcile(context.Background(), &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, jobs); err != nil {
		t.Fatal(err)
	}
	// Runner big-r1 was minted for "big" but took "small".
	l.handleJobStarted(startedAs("big-r1", "small", "cpu-cores-1"))
	if got := l.committedSize(); got.cores != 1 || got.gb != 4 {
		t.Errorf("committed after JobStarted = %+v, want 1 core 4 GiB", got)
	}
	stop()
	if got := l.committedSize(); got != (jobSize{}) {
		t.Errorf("committed after exit = %+v, want 0 (not negative)", got)
	}
}

func TestJobStartedUnknownRunnerIgnored(t *testing.T) {
	l, stop := cpuListener()
	defer stop()
	if err := l.reconcile(context.Background(), &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, []*scaleset.JobAssigned{assigned(1, "big", "cpu-cores-4")}); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	l.handleJobStarted(startedMsg("ghost-runner", "cpu-cores-1"))
	if got := l.committedSize(); got.cores != 4 {
		t.Errorf("committed cores = %d, want 4 unchanged", got.cores)
	}
	if !strings.Contains(buf.String(), "ghost-runner") {
		t.Errorf("log %q does not name the unknown runner", buf.String())
	}
}

// With the budget freed, the next round dispatches the runner that was denied.
// The first runner really holds the budget and gives it up through its own
// exit, not through a ledger edit.
func TestReconcileDispatchesAfterRelease(t *testing.T) {
	release := make(chan struct{})
	mnt := &recordingMinter{config: "jit"}
	l := New(&fakeSession{}, mnt, &recordingProvisioner{block: release}, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 2, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	ctx := context.Background()
	// 2-core host at reserve 10: budget 1 core, which the first runner fills.
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if len(mnt.gotNames) != 1 || l.committedSize().cores != 1 {
		t.Fatalf("first round minted %d runners holding %d cores, want 1 runner holding 1", len(mnt.gotNames), l.committedSize().cores)
	}
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}
	if err := l.reconcile(ctx, stats, nil); err != nil {
		t.Fatal(err)
	}
	if len(mnt.gotNames) != 1 {
		t.Fatalf("minted %d runners while the budget was full, want 1", len(mnt.gotNames))
	}
	close(release)
	l.wg.Wait()
	if got := l.committedSize(); got != (jobSize{}) {
		t.Fatalf("committed after the first runner exited = %+v, want 0", got)
	}
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, nil); err != nil {
		t.Fatal(err)
	}
	l.wg.Wait()
	if len(mnt.gotNames) != 2 {
		t.Errorf("minted %d runners after release, want 2", len(mnt.gotNames))
	}
}

// No GPU has room: the message loop still reaches AcquireJobs, and no runner is
// minted onto the full card.
func TestRunKeepsPollingWhenNoGPUFits(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polledAfter2 := make(chan struct{}, 1)
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{
			msgWithAssigned(1, 1, assigned(1, "a", "vram-gb-16")),
			{
				MessageID:            2,
				Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
				JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 77}}},
			},
		},
		// The poll after message 2 runs only once its acquire and dispatch are done.
		beforePoll: func(last int) {
			if last == 2 {
				select {
				case polledAfter2 <- struct{}{}:
				default:
				}
			}
		},
	}
	mnt := &recordingMinter{config: "jit"}
	l := New(sess, mnt, &recordingProvisioner{}, Config{
		Image:      "img-gpu",
		GPUProbe:   stubGPUProbe{gpus: []GPU{rtx5090(0, 30000)}},
		Reserve:    20,
		MaxRunners: 100,
	})
	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()
	select {
	case <-polledAfter2:
	case <-time.After(2 * time.Second):
		t.Fatal("message loop stalled: it never polled again after the second message while no GPU fit")
	}
	if got := sess.acquiredReqIDs; len(got) != 1 || len(got[0]) != 1 || got[0][0] != 77 {
		t.Errorf("acquired %v, want [[77]]", got)
	}
	if len(mnt.gotNames) != 0 {
		t.Errorf("minted %v onto a card with no room", mnt.gotNames)
	}
	if got := l.vramCommitted(0); got != 0 {
		t.Errorf("card 0 committed = %d, want 0", got)
	}
	cancel()
	<-done
}

func TestGPUMaxVRAMChargeAndJobStarted(t *testing.T) {
	release := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release}, Config{
		GPUProbe:   stubGPUProbe{gpus: []GPU{rtx5090(0, 0), rtx5090(1, 0)}},
		Reserve:    20,
		MaxRunners: 100,
	})
	ctx := context.Background()
	// 25 GiB budget per card: runner "first" holds 16 GiB on card 0.
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, []*scaleset.JobAssigned{assigned(1, "first", "vram-gb-16")}); err != nil {
		t.Fatal(err)
	}
	if got := l.vramCommitted(0); got != 16 {
		t.Fatalf("card 0 committed = %d, want 16", got)
	}
	// "second" is vram-gb-8 but a vram-gb-16 assignment is known: 16 does not
	// fit card 0 beside the first runner, so it must go to card 1 at 16.
	jobs := []*scaleset.JobAssigned{assigned(2, "second", "vram-gb-8")}
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}, jobs); err != nil {
		t.Fatal(err)
	}
	if a, b := l.vramCommitted(0), l.vramCommitted(1); a != 16 || b != 16 {
		t.Fatalf("committed (card 0, card 1) = (%d, %d), want (16, 16)", a, b)
	}
	// Runner second-r2 took a job other than the one it was minted for.
	l.handleJobStarted(startedAs("second-r2", "other", "vram-gb-8"))
	if a, b := l.vramCommitted(0), l.vramCommitted(1); a != 16 || b != 8 {
		t.Errorf("after JobStarted committed (card 0, card 1) = (%d, %d), want (16, 8)", a, b)
	}
	l.handleJobStarted(startedAs("ghost-runner", "ghost", "vram-gb-1"))
	if a, b := l.vramCommitted(0), l.vramCommitted(1); a != 16 || b != 8 {
		t.Errorf("after a JobStarted for an unknown runner committed (card 0, card 1) = (%d, %d), want (16, 8) unchanged", a, b)
	}
	close(release)
	l.wg.Wait()
	if a, b := l.vramCommitted(0), l.vramCommitted(1); a != 0 || b != 0 {
		t.Errorf("after exit committed = (%d, %d), want (0, 0)", a, b)
	}
}

// runUntilInFlight runs Listen over msgs with provisioning held, waits until
// want runners are in flight, then calls check before releasing them.
func runUntilInFlight(t *testing.T, l *Listener, sess *fakeSession, block chan struct{}, want int64, check func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess.cancel = cancel
	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()
	deadline := time.Now().Add(2 * time.Second)
	for l.inFlight.Load() != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := l.inFlight.Load(); got != want {
		t.Errorf("in flight = %d, want %d", got, want)
	}
	check()
	close(block)
	<-done
}

// Review round 2: an envelope that assigns a job and also reports it started or
// completed must not leave the job in the known set, or its size inflates the
// next runner's charge.
func TestEnvelopeAssignedThenStartedNotKnown(t *testing.T) {
	for name, retire := range map[string]func(m *scaleset.RunnerScaleSetMessage){
		"started": func(m *scaleset.RunnerScaleSetMessage) {
			js := &scaleset.JobStarted{RunnerName: "other"}
			js.JobID = "big"
			js.RequestLabels = []string{"cpu-cores-4"}
			m.JobStartedMessages = []*scaleset.JobStarted{js}
		},
		"completed": func(m *scaleset.RunnerScaleSetMessage) {
			jc := &scaleset.JobCompleted{}
			jc.JobID = "big"
			m.JobCompletedMessages = []*scaleset.JobCompleted{jc}
		},
	} {
		t.Run(name, func(t *testing.T) {
			block := make(chan struct{})
			m := msgWithAssigned(1, 1, assigned(1, "big", "cpu-cores-4"))
			retire(m)
			sess := &fakeSession{messages: []*scaleset.RunnerScaleSetMessage{m}}
			l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{block: block}, Config{
				Image:      "img",
				HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
				Reserve:    10,
				MaxRunners: 100,
			})
			runUntilInFlight(t, l, sess, block, 1, func() {
				if got := l.committedSize(); got != defaultJob {
					t.Errorf("committed = %+v, want the default job %+v (the retired job is not known)", got, defaultJob)
				}
			})
		})
	}
}

// Review round 2: a nonempty envelope without statistics (a JobStarted that
// frees budget) must still retry admission against the last statistics.
func TestEnvelopeWithoutStatsRetriesAdmission(t *testing.T) {
	block := make(chan struct{})
	started := &scaleset.JobStarted{RunnerName: "a-r1"}
	started.JobID = "a"
	started.RequestLabels = []string{"cpu-cores-1"}
	sess := &fakeSession{messages: []*scaleset.RunnerScaleSetMessage{
		msgWithAssigned(1, 1, assigned(1, "a", "cpu-cores-4")),
		msgWithAssigned(2, 2, assigned(2, "b", "cpu-cores-4")),
		{MessageID: 3, JobStartedMessages: []*scaleset.JobStarted{started}},
	}}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{block: block}, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	// Runner a holds 4 of 7 cores, so b (4 cores) is denied until a's charge
	// drops to the 1 core it really declared.
	runUntilInFlight(t, l, sess, block, 2, func() {})
}

// Review round 2: re-attribution must clamp against the pinned card's own
// budget even when a later successful probe omits that card.
func TestJobStartedGPUCardMissingFromProbe(t *testing.T) {
	release := make(chan struct{})
	probe := &switchGPUProbe{gpus: []GPU{rtx5090(0, 0)}}
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release}, Config{
		GPUProbe:   probe,
		Reserve:    20,
		MaxRunners: 100,
	})
	ctx := context.Background()
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, []*scaleset.JobAssigned{assigned(1, "r", "vram-gb-16")}); err != nil {
		t.Fatal(err)
	}
	probe.mu.Lock()
	probe.gpus = []GPU{rtx5090(1, 0)} // a good probe that no longer lists card 0
	probe.mu.Unlock()
	if err := l.reconcile(ctx, &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}, nil); err != nil {
		t.Fatal(err)
	}
	l.handleJobStarted(startedMsg("r-r1", "vram-gb-all"))
	if got := l.vramCommitted(0); got != 25 {
		t.Errorf("card 0 committed = %d, want 25 (its own budget, not the whole-GPU sentinel)", got)
	}
	close(release)
	l.wg.Wait()
	if got := l.vramCommitted(0); got != 0 {
		t.Errorf("card 0 committed after exit = %d, want 0", got)
	}
}

// A JobStarted for a runner the listener does not hold leaves every charge
// unchanged, but its job has started somewhere, so it is no longer a known
// assignment and stops sizing the next runner.
func TestListenUnknownJobStartedRetiresJobOnly(t *testing.T) {
	block := make(chan struct{})
	sess := &fakeSession{messages: []*scaleset.RunnerScaleSetMessage{
		msgWithAssigned(1, 1, assigned(1, "big", "cpu-cores-4"), assigned(2, "mid", "cpu-cores-2")),
		{
			MessageID:          2,
			Statistics:         &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
			JobStartedMessages: startedAs("ghost-runner", "big", "cpu-cores-4"),
		},
	}}
	l := New(sess, &recordingMinter{config: "jit"}, &recordingProvisioner{block: block}, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	// The first runner holds 4 of 7 cores. With "big" retired the second is
	// charged "mid"'s 2 cores and fits; were "big" still known it would be
	// charged 4 and denied.
	runUntilInFlight(t, l, sess, block, 2, func() {
		if got := l.committedSize(); got.cores != 6 || got.gb != 24 {
			t.Errorf("committed = %+v, want 6 cores 24 GiB (4 unchanged + 2 for the next runner)", got)
		}
	})
	if !strings.Contains(buf.String(), "ghost-runner") {
		t.Errorf("log %q does not name the unknown runner", buf.String())
	}
}

// Review round 3: a worker must give up its charge record BEFORE its assignment
// key becomes reusable, or a redelivery admitted in between mints a replacement
// under the same JIT name that the old worker's exit then deletes (#192). The
// record's lock is held so the exiting goroutine parks at that step; while it
// is parked the assignment key must still be reserved.
func TestAssignmentKeyHeldUntilWorkerRecordGone(t *testing.T) {
	release := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release}, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	if err := l.reconcile(context.Background(), &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}, []*scaleset.JobAssigned{assigned(1, "dup", "cpu-cores-1")}); err != nil {
		t.Fatal(err)
	}
	reserved := func() bool {
		l.assignedMu.Lock()
		defer l.assignedMu.Unlock()
		_, ok := l.assigned["dup"]
		return ok
	}
	l.ledger.mu.Lock()
	close(release)
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if !reserved() {
			t.Error("assignment key was released while the worker record was still held")
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	l.ledger.mu.Unlock()
	l.wg.Wait()
}
