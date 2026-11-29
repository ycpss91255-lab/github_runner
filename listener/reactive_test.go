package listener

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// countingProbe returns an over-the-line reading for its first overUntil calls,
// then a healthy one, so a test can prove admission re-probes after settling.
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
	nearLine.committedCores.Store(6)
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
// budget is 7 cores, so 7 undeclared (one-core) shards run and the 8th parks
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
	l := New(sess, &recordingMinter{config: "jit"}, probe, Config{
		Image:        "img",
		HostProbe:    stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:      10,
		SettleWindow: time.Millisecond,
		MaxRunners:   100,
	})

	done := make(chan struct{})
	go func() { _ = l.Listen(ctx); close(done) }()

	// Exactly 7 may start; the 8th must park (reactive gate, not the semaphore).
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
		// good: the 8th is parked, waiting for headroom.
	}
	if got := probe.peakLive(); got > 7 {
		t.Fatalf("peak concurrency %d breached the reserve line (want <= 7)", got)
	}

	// Self-heal: releasing the running shards frees headroom, so the 8th admits.
	close(probe.release)
	select {
	case <-probe.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the parked 8th shard never admitted after a slot freed")
	}
	cancel()
	<-done
	if got := probe.peakLive(); got > 7 {
		t.Fatalf("peak concurrency %d breached the reserve line over the whole run", got)
	}
}

// Near/over the line, admission settles and re-probes rather than admitting or
// giving up: once headroom returns, the parked job admits.
func TestAdmitOneSettlesThenAdmits(t *testing.T) {
	p := &countingProbe{
		overUntil: 2,
		over:      HostResources{Free: map[Resource]float64{ResourceCPU: 0.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64},
		ok:        HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64},
	}
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{HostProbe: p, Reserve: 10, SettleWindow: time.Millisecond, MaxRunners: 100})
	if !l.admitOne(context.Background(), jobSize{1, 4}) {
		t.Fatal("admitOne should admit once headroom returns")
	}
	if p.callCount() < 3 {
		t.Errorf("expected re-probing after settle, calls = %d, want >= 3", p.callCount())
	}
}

// A context cancelled while admission is parked over the line unblocks cleanly
// (returns false) rather than settling forever.
func TestAdmitOneCtxCancelUnblocks(t *testing.T) {
	p := &countingProbe{
		overUntil: 1 << 30, // always over the line
		over:      HostResources{Free: map[Resource]float64{ResourceCPU: 0.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64},
	}
	l := New(&fakeSession{}, &recordingMinter{}, &recordingProvisioner{},
		Config{HostProbe: p, Reserve: 10, SettleWindow: time.Hour, MaxRunners: 100})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	if l.admitOne(ctx, jobSize{1, 4}) {
		t.Fatal("admitOne must return false when the context is cancelled while over the line")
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
	ctx, cancel := context.WithCancel(context.Background())
	sess := &fakeSession{
		messages: []*scaleset.RunnerScaleSetMessage{msgWithAssigned(1, len(jobs), jobs...)},
		cancel:   cancel,
	}
	prov := &labelProbe{started: make(chan string, len(jobs)), release: make(chan struct{})}
	l := New(sess, &recordingMinter{config: "jit"}, prov, Config{
		Image:        "img",
		HostProbe:    stubProbe{res: HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}},
		Reserve:      10,
		SettleWindow: time.Millisecond,
		MaxRunners:   100,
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

// A cpu-cores-all job takes the whole budget, so a second one parks until the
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
		t.Fatal("the parked cpu-cores-all job never started after the first finished")
	}
}

// Declared cores pack up to the budget: 4 + 2 fit in 7, a further 4 waits.
func TestDeclaredCoresPackUpToTheBudget(t *testing.T) {
	prov, stop := heldListen(t,
		assigned(1, "four", "cpu", "cpu-cores-4"),
		assigned(2, "two", "cpu", "cpu-cores-2"),
		assigned(3, "four-more", "cpu", "cpu-cores-4"),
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
