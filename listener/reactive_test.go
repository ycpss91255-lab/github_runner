package listener

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// countingProbe returns an over-the-line reading for its first overUntil calls,
// then a healthy one, so a test can prove a denied dispatch is admitted on a
// later round, which probes again.
type countingProbe struct {
	mu        sync.Mutex
	calls     int
	overUntil int
	over      HostResources
	ok        HostResources
	err       error
}

func (p *countingProbe) Probe(context.Context) (HostResources, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.err != nil {
		return HostResources{}, p.err
	}
	if p.calls <= p.overUntil {
		return p.over, nil
	}
	return p.ok, nil
}

func (p *countingProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Local capacity snapshots estimate headroom. MaxRunners is set high so the
// reactive calculation determines the snapshot.
func TestReactiveCapacityFromHeadroom(t *testing.T) {
	newL := func(p HostProbe) *Listener {
		return New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
			Config{HostProbe: p, Reserve: 10, MaxRunners: 100})
	}
	// Abundant: 8 cores, reserve 0.10 -> a budget of 7 one-core jobs.
	abundant := newL(stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}})
	if got := abundant.capacityFor(0); got != 7 {
		t.Errorf("abundant capacity = %d, want 7", got)
	}
	// Six cores committed: exactly one more one-core job fits.
	nearLine := newL(stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 0.30, ResourceMem: 1.0}, Cores: 8, MemGB: 64}})
	holdCharge(nearLine, "held", ledgerWorker{size: jobSize{cores: 6}, gpu: -1})
	if got := nearLine.capacityFor(0); got != 1 {
		t.Errorf("near-line capacity = %d, want 1", got)
	}
	// loadavg over the line: nothing more fits.
	busy := newL(stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 0.05, ResourceMem: 1.0}, Cores: 8, MemGB: 64}})
	if got := busy.capacityFor(0); got != 0 {
		t.Errorf("over-the-line capacity = %d, want 0", got)
	}
	// Probe failure: conservative 1, never 0.
	failing := newL(stubProbe{err: errors.New("probe boom")})
	if got := failing.capacityFor(0); got != 1 {
		t.Errorf("probe-failure capacity = %d, want 1 (conservative)", got)
	}
}

// The #163 success criterion: a burst of 8 CPU-heavy shards arriving in one
// message must never breach the 10% line. On an 8-core host (cpu free 1.0) the
// budget is 7 cores, so 7 undeclared (one-core) shards run and the 8th is not admitted
// until a slot frees, self-healing when a job finishes. The
// safety ceiling (MaxRunners) is set high so only the reactive gate binds.
func TestReactiveBurstNeverBreachesReserve(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	jobs := make([]*scaleset.JobAssigned, 8)
	for i := range jobs {
		jobs[i] = assigned(int64(i+1), string(rune('a'+i)))
	}
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{msgWithAssigned(1, 8, jobs...)},
		cancel:   cancel,
	}
	probe := &concurrencyProbe{
		started: make(chan struct{}, 8),
		release: make(chan struct{}),
	}
	sess.idleGate = probe.release
	l := New(sess, &recordingMinter{config: "jit"}, probe, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Exactly 7 may start; the 8th must not start (reactive gate, not the semaphore).
	for i := 0; i < 7; i++ {
		select {
		case <-probe.started:
		case <-time.After(2 * time.Second):
			t.Fatalf("only %d of 7 shards started before the reserve line", i)
		}
	}
	select {
	case <-probe.started:
		t.Fatal("an 8th shard started -- the burst breached the 10% reserve line")
	case <-time.After(150 * time.Millisecond):
		// good: the 8th is not admitted, waiting for headroom.
	}
	if got := probe.peakLive(); got > 7 {
		t.Fatalf("peak concurrency %d breached the reserve line (want <= 7)", got)
	}

	// Self-heal: releasing the running shards frees headroom, so the 8th admits.
	close(probe.release)
	select {
	case <-probe.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the unadmitted 8th shard never admitted after a slot freed")
	}
	cancel()
	<-done
	if got := probe.peakLive(); got > 7 {
		t.Fatalf("peak concurrency %d breached the reserve line over the whole run", got)
	}
}

// Near/over the line, admission probes once and denies without waiting (#192);
// the next decision re-probes and admits once headroom returns.
func TestAdmitOneDeniesThenAdmitsOnNextProbe(t *testing.T) {
	p := &countingProbe{
		overUntil: 1,
		over:      HostResources{Free: map[Resource]float64{ResourceCPU: 0.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64},
		ok:        HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64},
	}
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{HostProbe: p, Reserve: 10, MaxRunners: 100})
	if _, _, ok := l.admitOne(context.Background(), jobSize{1, 4}); ok {
		t.Fatal("admitOne must deny while over the line")
	}
	if p.callCount() != 1 {
		t.Errorf("probe calls after a denial = %d, want 1", p.callCount())
	}
	if _, _, ok := l.admitOne(context.Background(), jobSize{1, 4}); !ok {
		t.Fatal("admitOne should admit once headroom returns")
	}
}

func TestRecoveredProbeAccountsForRAMChargedDuringFailure(t *testing.T) {
	release := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release},
		Config{HostProbe: stubProbe{err: errors.New("probe failed")}, MaxRunners: 20, Reserve: 10})
	defer func() {
		close(release)
		l.wg.Wait()
	}()

	ctx := context.Background()
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(ctx, stats, []*scaleset.JobAssigned{assigned(1, "ram", "ram-gb-32")}); err != nil {
		t.Fatal(err)
	}
	l.probe = stubProbe{res: HostResources{
		Free: map[Resource]float64{ResourceCPU: 1, ResourceMem: 1}, Cores: 16, MemGB: 64,
	}}
	// The recovered RAM budget is 57 GiB, of which 32 are already held.
	if got := l.reactiveCapacity(ctx); got != 6 {
		t.Errorf("spare capacity after probe recovery = %d, want 6", got)
	}
}

func TestReconcileCancellationDoesNotChargeJob(t *testing.T) {
	for _, slotFull := range []bool{false, true} {
		t.Run(fmt.Sprintf("slot full=%t", slotFull), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			probe := cancelOnProbe{cancel: cancel, host: HostResources{
				Free: map[Resource]float64{ResourceCPU: 1, ResourceMem: 1}, Cores: 8, MemGB: 64,
			}}
			minter := &recordingMinter{config: "jit"}
			l := New(&fakeSession{}, minter, &recordingProvisioner{}, Config{HostProbe: probe, MaxRunners: 1})
			if slotFull {
				l.sem <- struct{}{}
			}
			stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
			if err := l.reconcile(ctx, stats, []*scaleset.JobAssigned{assigned(1, "job", "cpu-cores-all", "ram-gb-all")}); err != nil {
				t.Fatal(err)
			}
			if got := l.committedSize(); got != (jobSize{}) {
				t.Errorf("committed after cancellation = %+v, want zero", got)
			}
		})
	}
}

type cancelOnProbe struct {
	cancel context.CancelFunc
	host   HostResources
}

func (p cancelOnProbe) Probe(context.Context) (HostResources, error) {
	p.cancel()
	return p.host, nil
}

// heldListen runs one message of assigned jobs against an idle 8-core host
// (budget 7 at reserve 10) and returns the provisioner that holds every job
// until release is closed, so a test can see which jobs were admitted together.
func heldListen(t *testing.T, jobs ...*scaleset.JobAssigned) (*labelProbe, func()) {
	t.Helper()
	return heldListenMsgs(t, len(jobs), msgWithAssigned(1, len(jobs), jobs...))
}

// heldListenMsgs is heldListen over scripted messages; capacity bounds how many
// started jobs the provisioner can queue.
func heldListenMsgs(t *testing.T, capacity int, msgs ...*scaleset.RunnerScaleSetMessage) (*labelProbe, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sess := &fakeSession{
		messages: msgs,
		cancel:   cancel,
	}
	prov := &labelProbe{started: make(chan string, capacity), release: make(chan struct{})}
	sess.idleGate = prov.release
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{
		Image:      "img",
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:    10,
		MaxRunners: 100,
	})
	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()
	return prov, func() { cancel(); prov.releaseAll(); <-done }
}

// labelProbe records the job id of each Provision as it starts and holds it
// until release is closed.
type labelProbe struct {
	started chan string
	release chan struct{}
	once    sync.Once
}

func (p *labelProbe) Provision(ctx context.Context, req ProvisionRequest) error {
	p.started <- req.JobID
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	return nil
}

func (p *labelProbe) releaseAll() { p.once.Do(func() { close(p.release) }) }

func (p *labelProbe) next(t *testing.T, within time.Duration) (string, bool) {
	t.Helper()
	select {
	case id := <-p.started:
		return id, true
	case <-time.After(within):
		return "", false
	}
}

// A cpu-cores-all job takes the whole budget, so a second one is not admitted until the
// first finishes: whole-host bats shards run one at a time on a host.
func TestCoresAllJobsRunOneAtATime(t *testing.T) {
	prov, stop := heldListen(t,
		assigned(1, "all-a", "self-hosted", "cpu", "cpu-cores-all"),
		assigned(2, "all-b", "self-hosted", "cpu", "cpu-cores-all"),
	)
	defer stop()
	if _, ok := prov.next(t, 2*time.Second); !ok {
		t.Fatal("the first cpu-cores-all job never started on an idle host")
	}
	if id, ok := prov.next(t, 150*time.Millisecond); ok {
		t.Fatalf("job %s started beside a cpu-cores-all job", id)
	}
	prov.releaseAll()
	if _, ok := prov.next(t, 2*time.Second); !ok {
		t.Fatal("the blocked cpu-cores-all job never started after the first finished")
	}
}

// Declared cores pack up to the budget once JobStarted retires the larger
// declarations (#192): runners are charged the largest known assignment (4
// cores), so only one starts until the 4-core job has started; then the
// runner for the 2-core job fits (4 + 2 of 7), and a further 4 does not.
func TestDeclaredCoresPackUpToTheBudget(t *testing.T) {
	prov, stop := heldListenMsgs(t, 3,
		msgWithAssigned(1, 2,
			assigned(1, "four", "cpu", "cpu-cores-4"),
			assigned(2, "two", "cpu", "cpu-cores-2"),
		),
		&scaleset.RunnerScaleSetMessage{
			MessageID:          2,
			Statistics:         &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
			JobStartedMessages: startedMsg("four-r1", "cpu", "cpu-cores-4"),
		},
		msgWithAssigned(3, 3, assigned(3, "four-more", "cpu", "cpu-cores-4")),
	)
	defer stop()
	for i := 0; i < 2; i++ {
		if _, ok := prov.next(t, 2*time.Second); !ok {
			t.Fatalf("only %d of the 2 jobs that fit (4+2 of 7 cores) started", i)
		}
	}
	if id, ok := prov.next(t, 150*time.Millisecond); ok {
		t.Fatalf("job %s started although 6 of 7 cores were committed and it declares 4", id)
	}
}

// Declared RAM binds on its own: two ram-gb-32 jobs do not fit a 57 GB budget,
// though their single cores would.
func TestDeclaredRAMBindsBeforeCores(t *testing.T) {
	prov, stop := heldListen(t,
		assigned(1, "big-a", "cpu", "ram-gb-32"),
		assigned(2, "big-b", "cpu", "ram-gb-32"),
	)
	defer stop()
	if _, ok := prov.next(t, 2*time.Second); !ok {
		t.Fatal("the first ram-gb-32 job never started")
	}
	if id, ok := prov.next(t, 150*time.Millisecond); ok {
		t.Fatalf("job %s started although 32 of 57 GB were committed and it declares 32", id)
	}
}

// --- shared-GPU admission by declared VRAM (#180) ---------------------------

// gpuHoldProvisioner records each ProvisionRequest as it starts and holds the
// job until release is closed, so a test can see which GPU jobs ran together
// and where each was pinned.
type gpuHoldProvisioner struct {
	started chan ProvisionRequest
	release chan struct{}
	once    sync.Once
}

func (p *gpuHoldProvisioner) Provision(ctx context.Context, req ProvisionRequest) error {
	p.started <- req
	select {
	case <-p.release:
	case <-ctx.Done():
	}
	return nil
}

func (p *gpuHoldProvisioner) releaseAll() { p.once.Do(func() { close(p.release) }) }

func (p *gpuHoldProvisioner) next(t *testing.T, within time.Duration) (ProvisionRequest, bool) {
	t.Helper()
	select {
	case req := <-p.started:
		return req, true
	case <-time.After(within):
		return ProvisionRequest{}, false
	}
}

// gpuDevicesAll is a type's device list on a two-GPU host.
var gpuDevicesAll = []string{"/dev/nvidia0", "/dev/nvidia1", "/dev/nvidiactl", "/dev/nvidia-uvm"}

// heldGPUListen runs one message of assigned jobs against a vram-mode listener
// over the given GPUs (reserve 20) and returns the holding provisioner.
func heldGPUListen(t *testing.T, gpus []GPU, jobs ...*scaleset.JobAssigned) (*gpuHoldProvisioner, func()) {
	t.Helper()
	return heldGPUListenMsgs(t, gpus, len(jobs), msgWithAssigned(1, len(jobs), jobs...))
}

// heldGPUListenMsgs is heldGPUListen over scripted messages.
func heldGPUListenMsgs(t *testing.T, gpus []GPU, capacity int, msgs ...*scaleset.RunnerScaleSetMessage) (*gpuHoldProvisioner, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sess := &fakeSession{
		messages: msgs,
		cancel:   cancel,
	}
	prov := &gpuHoldProvisioner{started: make(chan ProvisionRequest, capacity), release: make(chan struct{})}
	sess.idleGate = prov.release
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{
		Image:      "img-gpu",
		Devices:    gpuDevicesAll,
		Runtime:    "nvidia",
		GPUProbe:   stubGPUProbe{gpus: gpus},
		Reserve:    20,
		MaxRunners: 100,
	})
	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()
	return prov, func() { cancel(); prov.releaseAll(); <-done }
}

// Jobs whose declarations fit share one GPU: 8 + 8 of a 25 GiB budget run
// together on GPU 0, and a further 16 waits.
func TestVRAMJobsShareOneGPU(t *testing.T) {
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3}
	prov, stop := heldGPUListenMsgs(t, []GPU{rtx5090(0, 0)}, 3,
		msgWithAssigned(1, 3,
			assigned(1, "eight-a", "gpu", "vram-gb-8"),
			assigned(2, "eight-b", "gpu", "vram-gb-8"),
			assigned(3, "sixteen", "gpu", "vram-gb-16"),
		),
		&scaleset.RunnerScaleSetMessage{MessageID: 2, Statistics: stats, JobStartedMessages: startedMsg("eight-a-r1", "gpu", "vram-gb-8")},
		&scaleset.RunnerScaleSetMessage{MessageID: 3, Statistics: stats, JobStartedMessages: startedMsg("eight-b-r2", "gpu", "vram-gb-8")},
	)
	defer stop()
	// Runners are charged the largest known declaration (16, #192) and the
	// JobStarted messages bring each down to its real 8.
	for i := 0; i < 2; i++ {
		req, ok := prov.next(t, 2*time.Second)
		if !ok {
			t.Fatalf("only %d of the 2 vram-gb-8 jobs that fit a 25 GiB budget started", i)
		}
		if req.GPU != 0 || req.VRAMGB != 16 {
			t.Errorf("job %s pinned to GPU %d with %d GiB, want GPU 0 with the dispatch-time 16", req.JobID, req.GPU, req.VRAMGB)
		}
	}
	if req, ok := prov.next(t, 150*time.Millisecond); ok {
		t.Fatalf("job %s started although 16 of 25 GiB were committed and it declares 16", req.JobID)
	}
}

// The request carries the total VRAM of the card the job was admitted onto
// (#185), so the job can turn its charge into a fraction of that card. GPU 0
// is busy, so the job lands on GPU 1, a 16380 MiB card, not the 32607 MiB one.
func TestPinnedJobRequestCarriesAdmittedCardTotal(t *testing.T) {
	prov, stop := heldGPUListen(t, []GPU{rtx5090(0, 30000), rtx2000(1, 0)},
		assigned(1, "four", "gpu", "vram-gb-4"),
	)
	defer stop()
	req, ok := prov.next(t, 2*time.Second)
	if !ok {
		t.Fatal("the vram-gb-4 job never started")
	}
	if req.GPU != 1 {
		t.Fatalf("job pinned to GPU %d, want GPU 1", req.GPU)
	}
	if req.VRAMTotalMiB != 16380 {
		t.Errorf("VRAMTotalMiB = %d, want 16380 (the admitted card, not 32607)", req.VRAMTotalMiB)
	}
}

// admitGPU hands back the admitted card's own total (#185) rather than leaving
// the caller to look it up in a snapshot the reporter may replace; a job with
// no pin (no reading ever) gets 0.
func TestAdmitGPUReturnsAdmittedCardTotal(t *testing.T) {
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{GPUProbe: stubGPUProbe{gpus: []GPU{rtx5090(0, 30000), rtx2000(1, 0)}},
			Reserve: 20, MaxRunners: 100})
	gpu, _, _, total, ok := l.admitGPU(context.Background(), []string{"vram-gb-4"})
	if !ok || gpu != 1 || total != 16380 {
		t.Fatalf("admitGPU = (gpu %d, total %d, %v), want (1, 16380, true)", gpu, total, ok)
	}

	idle := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{GPUProbe: stubGPUProbe{err: errors.New("no nvidia-smi")}, Reserve: 20, MaxRunners: 100})
	gpu, _, _, total, ok = idle.admitGPU(context.Background(), []string{"vram-gb-1"})
	if !ok || gpu != -1 || total != 0 {
		t.Fatalf("unpinned admitGPU = (gpu %d, total %d, %v), want (-1, 0, true)", gpu, total, ok)
	}
}

// A job with no vram-gb label holds the whole GPU, so a second one waits for
// the first to finish: today's one-job-per-GPU behaviour is the default.
func TestUndeclaredGPUJobsRunOnePerGPU(t *testing.T) {
	prov, stop := heldGPUListen(t, []GPU{rtx5090(0, 0)},
		assigned(1, "plain-a", "self-hosted", "gpu"),
		assigned(2, "plain-b", "self-hosted", "gpu"),
	)
	defer stop()
	req, ok := prov.next(t, 2*time.Second)
	if !ok {
		t.Fatal("the first undeclared GPU job never started on an idle GPU")
	}
	if req.VRAMGB != 25 {
		t.Errorf("undeclared job charged %d GiB, want the whole 25 GiB budget", req.VRAMGB)
	}
	if req, ok := prov.next(t, 150*time.Millisecond); ok {
		t.Fatalf("job %s started beside a whole-GPU job", req.JobID)
	}
	prov.releaseAll()
	if _, ok := prov.next(t, 2*time.Second); !ok {
		t.Fatal("the blocked whole-GPU job never started after the first finished")
	}
}

// On a host with two GPUs, two whole-GPU jobs run at once, each pinned to its
// own GPU and handed only that GPU's device node.
func TestGPUJobsPinnedToDistinctGPUs(t *testing.T) {
	prov, stop := heldGPUListen(t, []GPU{rtx5090(0, 0), rtx5090(1, 0)},
		assigned(1, "plain-a", "gpu"),
		assigned(2, "plain-b", "gpu"),
	)
	defer stop()
	seen := map[int]ProvisionRequest{}
	for i := 0; i < 2; i++ {
		req, ok := prov.next(t, 2*time.Second)
		if !ok {
			t.Fatalf("only %d of 2 whole-GPU jobs started on a two-GPU host", i)
		}
		seen[req.GPU] = req
	}
	for _, idx := range []int{0, 1} {
		req, ok := seen[idx]
		if !ok {
			t.Fatalf("no job pinned to GPU %d; got %v", idx, seen)
		}
		want := []string{fmt.Sprintf("/dev/nvidia%d", idx), "/dev/nvidiactl", "/dev/nvidia-uvm"}
		if !equalStrings(req.Devices, want) {
			t.Errorf("GPU %d job devices = %v, want %v", idx, req.Devices, want)
		}
		if req.Runtime != "nvidia" {
			t.Errorf("GPU %d job runtime = %q, want nvidia", idx, req.Runtime)
		}
	}
}

// A GPU listener probes once per decision while no GPU has room, and admits on
// the next decision once one does (#192).
func TestAdmitGPUDeniesThenAdmitsOnNextProbe(t *testing.T) {
	p := &countingGPUProbe{overUntil: 1, over: []GPU{rtx5090(0, 30000)}, ok: []GPU{rtx5090(0, 0)}}
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{GPUProbe: p, Reserve: 20, MaxRunners: 100})
	if _, _, _, _, ok := l.admitGPU(context.Background(), []string{"vram-gb-4"}); ok {
		t.Fatal("admitGPU must deny while no GPU has room")
	}
	if p.callCount() != 1 {
		t.Errorf("probe calls after a denial = %d, want 1", p.callCount())
	}
	gpu, _, gb, _, ok := l.admitGPU(context.Background(), []string{"vram-gb-4"})
	if !ok || gpu != 0 || gb != 4 {
		t.Fatalf("admitGPU = (%d, %d, %v), want (0, 4, true) once the GPU frees", gpu, gb, ok)
	}
}

type countingGPUProbe struct {
	mu        sync.Mutex
	calls     int
	overUntil int
	over, ok  []GPU
}

func (p *countingGPUProbe) Probe(context.Context) ([]GPU, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.calls <= p.overUntil {
		return p.over, nil
	}
	return p.ok, nil
}

func (p *countingGPUProbe) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// VRAM is charged at dispatch and released when the job exits.
func TestVRAMChargedWhileRunningAndReleasedOnExit(t *testing.T) {
	release := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release},
		Config{GPUProbe: stubGPUProbe{gpus: []GPU{rtx5090(0, 0)}}, Reserve: 20, MaxRunners: 10})
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, []*scaleset.JobAssigned{assigned(1, "eight", "vram-gb-8")}); err != nil {
		t.Fatal(err)
	}
	if got := l.vramCommitted(0); got != 8 {
		t.Errorf("committed on GPU 0 while running = %d, want 8", got)
	}
	close(release)
	l.wg.Wait()
	if got := l.vramCommitted(0); got != 0 {
		t.Errorf("committed on GPU 0 after exit = %d, want 0", got)
	}
}

// A mint failure after admission returns the job's VRAM.
func TestVRAMReleasedOnMintError(t *testing.T) {
	boom := errors.New("mint failed")
	minter := &recordingMinter{onMint: func(context.Context, string) error { return boom }}
	l := New(&fakeSession{}, minter, &recordingProvisioner{},
		Config{GPUProbe: stubGPUProbe{gpus: []GPU{rtx5090(0, 0)}}, Reserve: 20, MaxRunners: 10})
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, []*scaleset.JobAssigned{assigned(1, "eight", "vram-gb-8")}); !errors.Is(err, boom) {
		t.Fatalf("reconcile error = %v, want the mint error", err)
	}
	if got := l.vramCommitted(0); got != 0 {
		t.Errorf("committed on GPU 0 after a mint failure = %d, want 0", got)
	}
}

// A socket workdir failure after admission returns the job's VRAM.
func TestVRAMReleasedOnWorkdirError(t *testing.T) {
	prov := &recordingProvisioner{}
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, prov, Config{
		GPUProbe: stubGPUProbe{gpus: []GPU{rtx5090(0, 0)}}, Reserve: 20, MaxRunners: 10,
		DockerSocket: "/var/run/docker.sock", OnJobErr: func(ProvisionRequest, error) {},
	})
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, []*scaleset.JobAssigned{assigned(1, "bad/id", "vram-gb-8")}); err != nil {
		t.Fatal(err)
	}
	if got := prov.jobCount(); got != 0 {
		t.Fatalf("a job with an unsafe socket job id was provisioned (%d)", got)
	}
	if got := l.vramCommitted(0); got != 0 {
		t.Errorf("committed on GPU 0 after a workdir failure = %d, want 0", got)
	}
}

// Cancellation while waiting for the slot or during the GPU probe never charges VRAM.
func TestReconcileCancellationDoesNotChargeVRAM(t *testing.T) {
	for _, slotFull := range []bool{false, true} {
		t.Run(fmt.Sprintf("slot full=%t", slotFull), func(t *testing.T) {
			// The timeout only stops a wrong implementation from hanging the suite.
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			probe := cancelOnGPUProbe{cancel: cancel, gpus: []GPU{rtx5090(0, 0)}}
			l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{},
				Config{GPUProbe: probe, Reserve: 20, MaxRunners: 1})
			if slotFull {
				l.sem <- struct{}{}
			}
			stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
			if err := l.reconcile(ctx, stats, []*scaleset.JobAssigned{assigned(1, "job", "vram-gb-all")}); err != nil {
				t.Fatal(err)
			}
			if got := l.vramCommitted(0); got != 0 {
				t.Errorf("committed after cancellation = %d, want 0", got)
			}
		})
	}
}

type cancelOnGPUProbe struct {
	cancel context.CancelFunc
	gpus   []GPU
}

func (p cancelOnGPUProbe) Probe(context.Context) ([]GPU, error) {
	p.cancel()
	return p.gpus, nil
}

// When the probe fails after a good reading, admission falls back to whole-GPU,
// one job per GPU, over the last known GPUs: only a GPU with nothing committed
// takes a job, and it is charged that GPU's whole budget.
func TestGPUAdmissionFailSafeUsesLastKnownGPUs(t *testing.T) {
	p := &switchGPUProbe{gpus: []GPU{rtx5090(0, 0), rtx5090(1, 0)}}
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{GPUProbe: p, Reserve: 20, MaxRunners: 100})
	ctx := context.Background()

	gpu, _, gb, _, ok := l.admitGPU(ctx, []string{"vram-gb-4"})
	if !ok || gpu != 0 || gb != 4 {
		t.Fatalf("healthy admitGPU = (%d, %d, %v), want (0, 4, true)", gpu, gb, ok)
	}
	first := holdCharge(l, "first", ledgerWorker{gpu: gpu, vramGB: gb})

	p.set(nil, errors.New("nvidia-smi failed"))
	gpu, _, gb, _, ok = l.admitGPU(ctx, []string{"vram-gb-1"})
	if !ok || gpu != 1 || gb != 25 {
		t.Fatalf("fail-safe admitGPU = (%d, %d, %v), want (1, 25, true): the empty GPU, whole", gpu, gb, ok)
	}
	holdCharge(l, "second", ledgerWorker{gpu: gpu, vramGB: gb})

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if gpu, _, gb, _, ok := l.admitGPU(short, []string{"vram-gb-1"}); ok {
		t.Fatalf("fail-safe admitted (%d, %d) although every known GPU holds a job", gpu, gb)
	}

	l.ledger.exit("first", first)
	gpu, _, gb, _, ok = l.admitGPU(ctx, []string{"vram-gb-1"})
	if !ok || gpu != 0 || gb != 25 {
		t.Fatalf("fail-safe admitGPU after release = (%d, %d, %v), want (0, 25, true)", gpu, gb, ok)
	}
}

// With no GPU reading ever, admission runs one job at a time on the host, not
// pinned to any GPU (-1).
func TestGPUAdmissionFailSafeWithoutAnyReading(t *testing.T) {
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{GPUProbe: stubGPUProbe{err: errors.New("no nvidia-smi")}, Reserve: 20, MaxRunners: 100})
	gpu, _, _, _, ok := l.admitGPU(context.Background(), []string{"vram-gb-1"})
	if !ok || gpu != -1 {
		t.Fatalf("admitGPU on an idle listener = (gpu %d, %v), want (-1, true)", gpu, ok)
	}
	l.inFlight.Store(1)
	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, _, _, ok := l.admitGPU(short, []string{"vram-gb-1"}); ok {
		t.Fatal("admitGPU without any reading admitted a second job beside a running one")
	}
}

// An unpinned fail-safe job keeps the type's devices as configured and sets no
// GPU index or VRAM on the request.
func TestGPUFailSafeJobIsNotPinned(t *testing.T) {
	prov := &recordingProvisioner{}
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, prov, Config{
		Devices: gpuDevicesAll, GPUProbe: stubGPUProbe{err: errors.New("no nvidia-smi")}, Reserve: 20, MaxRunners: 10,
	})
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, []*scaleset.JobAssigned{assigned(1, "job", "gpu")}); err != nil {
		t.Fatal(err)
	}
	l.wg.Wait()
	if prov.jobCount() != 1 {
		t.Fatalf("provisioned %d jobs, want 1", prov.jobCount())
	}
	req := prov.jobs[0]
	if req.GPU != -1 || req.VRAMGB != 0 || !req.GPUFallback {
		t.Errorf("fail-safe request GPU=%d VRAMGB=%d, want -1 and 0", req.GPU, req.VRAMGB)
	}
	if !equalStrings(req.Devices, gpuDevicesAll) {
		t.Errorf("fail-safe request devices = %v, want %v unchanged", req.Devices, gpuDevicesAll)
	}
}

// A cpu job is never pinned to a GPU: the request carries GPU -1 and no VRAM.
func TestCPUJobsAreNotPinnedToAGPU(t *testing.T) {
	prov := &recordingProvisioner{}
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, prov, Config{
		HostProbe:  stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1, ResourceMem: 1}, Cores: 8, MemGB: 64}},
		MaxRunners: 10,
	})
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, []*scaleset.JobAssigned{assigned(1, "cpu-job", "cpu")}); err != nil {
		t.Fatal(err)
	}
	l.wg.Wait()
	if prov.jobCount() != 1 {
		t.Fatalf("provisioned %d jobs, want 1", prov.jobCount())
	}
	if req := prov.jobs[0]; req.GPU != -1 || req.VRAMGB != 0 {
		t.Errorf("cpu request GPU=%d VRAMGB=%d, want -1 and 0", req.GPU, req.VRAMGB)
	}
}

// The snapshot capacity of a vram type is how many GPUs can still take a 1 GiB
// job, capped by the bound; a probe failure reports a conservative 1.
func TestVRAMCapacity(t *testing.T) {
	newL := func(p GPUProbe, bound int) *Listener {
		return New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
			Config{GPUProbe: p, Reserve: 20, MaxRunners: bound})
	}
	two := []GPU{rtx5090(0, 0), rtx5090(1, 0)}
	if got := newL(stubGPUProbe{gpus: two}, 100).capacityFor(0); got != 2 {
		t.Errorf("two idle GPUs: capacity = %d, want 2", got)
	}
	full := newL(stubGPUProbe{gpus: two}, 100)
	holdCharge(full, "held", ledgerWorker{gpu: 0, vramGB: 25})
	if got := full.capacityFor(1); got != 1 {
		t.Errorf("one GPU full: capacity = %d, want 1", got)
	}
	if got := newL(stubGPUProbe{gpus: two}, 1).capacityFor(0); got != 1 {
		t.Errorf("bound 1: capacity = %d, want 1", got)
	}
	busy := []GPU{rtx5090(0, 30000), rtx5090(1, 30000)}
	if got := newL(stubGPUProbe{gpus: busy}, 100).capacityFor(0); got != 0 {
		t.Errorf("both GPUs below the live reserve: capacity = %d, want 0", got)
	}
	if got := newL(stubGPUProbe{err: errors.New("boom")}, 100).capacityFor(0); got != 1 {
		t.Errorf("probe failure: capacity = %d, want 1 (conservative)", got)
	}
}

// A vram type keeps 20% of each GPU free unless it asks for more, and its
// goroutine safety ceiling is the host CPU count (the VRAM gate is the real
// limiter, as the cpu gate is for a reactive type).
func TestVRAMModeReserveAndBoundDefaults(t *testing.T) {
	l := New(nil, nil, nil, Config{GPUProbe: stubGPUProbe{gpus: []GPU{rtx5090(0, 0)}}})
	if !approxEqual(l.reserve, 0.20) {
		t.Errorf("default vram reserve = %v, want 0.20", l.reserve)
	}
	if l.bound != runtime.NumCPU() {
		t.Errorf("vram bound = %d, want runtime.NumCPU() = %d", l.bound, runtime.NumCPU())
	}
	l = New(nil, nil, nil, Config{GPUProbe: stubGPUProbe{}, Reserve: 30})
	if !approxEqual(l.reserve, 0.30) {
		t.Errorf("explicit vram reserve = %v, want 0.30", l.reserve)
	}
}

func TestGPUFailSafeRecoveryWaitsForUnpinnedJob(t *testing.T) {
	probe := &switchGPUProbe{err: errors.New("no nvidia-smi")}
	release := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &recordingProvisioner{block: release},
		Config{GPUProbe: probe, MaxRunners: 2})
	defer l.wg.Wait()
	defer close(release)
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, nil); err != nil {
		t.Fatal(err)
	}
	probe.set([]GPU{rtx5090(0, 0)}, nil)
	if got := l.capacityFor(1); got != 0 {
		t.Errorf("capacity with an unpinned job = %d, want 0", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, _, _, _, ok := l.admitGPU(ctx, []string{"vram-gb-1"}); ok {
		t.Fatal("probe recovery admitted work beside an unpinned job")
	}
}

func TestGPUSelectionUsesMinorForDeviceFiltering(t *testing.T) {
	gpu := rtx5090(0, 0)
	gpu.Minor = 1
	prov := &recordingProvisioner{}
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, prov,
		Config{GPUProbe: stubGPUProbe{gpus: []GPU{gpu}}, Devices: gpuDevicesAll})
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	if err := l.reconcile(context.Background(), stats, nil); err != nil {
		t.Fatal(err)
	}
	l.wg.Wait()
	req := prov.jobs[0]
	if req.GPU != 0 || !equalStrings(req.Devices, []string{"/dev/nvidia1", "/dev/nvidiactl", "/dev/nvidia-uvm"}) {
		t.Fatalf("request GPU=%d devices=%v, want index 0 and minor 1", req.GPU, req.Devices)
	}
}
