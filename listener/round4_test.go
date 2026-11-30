package listener

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

// gatedProvisioner holds the nth Provision call until gates[n] is closed.
type gatedProvisioner struct {
	gates []chan struct{}
	calls atomic.Int64
}

func (p *gatedProvisioner) Provision(_ context.Context, _ ProvisionRequest) error {
	n := int(p.calls.Add(1)) - 1
	<-p.gates[n]
	return nil
}

// swapProbe is a host probe whose reading a test can replace between calls.
type swapProbe struct {
	mu    sync.Mutex
	res   HostResources
	calls int
}

func (s *swapProbe) Probe(context.Context) (HostResources, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.res, nil
}

func (s *swapProbe) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *swapProbe) set(r HostResources) {
	s.mu.Lock()
	s.res = r
	s.mu.Unlock()
}

func hostOf(cores float64) HostResources {
	return HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: cores, MemGB: 64}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Review round 4 (#192): the same assignment can be redelivered and
// re-dispatched after its first runner exited. A JobStarted that was delayed
// from the first runner names that first runner, so it must not resize the
// replacement: every dispatch mints a runner name of its own.
func TestDelayedJobStartedDoesNotResizeReplacement(t *testing.T) {
	gates := []chan struct{}{make(chan struct{}), make(chan struct{})}
	mnt := &recordingMinter{config: "jit"}
	l := New(&fakeSession{}, mnt, &gatedProvisioner{gates: gates}, Config{
		Image: "img", HostProbe: stubProbe{res: hostOf(8)}, Reserve: 10, MaxRunners: 100,
	})
	ctx := context.Background()
	stats := &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}
	jobs := []*scaleset.JobAssigned{assigned(1, "job", "cpu-cores-4")}
	if err := l.reconcile(ctx, stats, jobs); err != nil {
		t.Fatal(err)
	}
	close(gates[0])
	waitFor(t, "first runner exit", func() bool { return l.inFlight.Load() == 0 })
	if err := l.reconcile(ctx, stats, jobs); err != nil {
		t.Fatal(err)
	}
	if len(mnt.gotNames) != 2 {
		t.Fatalf("minted %d runners, want 2", len(mnt.gotNames))
	}
	if mnt.gotNames[0] == mnt.gotNames[1] {
		t.Errorf("both dispatches minted the name %q", mnt.gotNames[0])
	}
	if got := l.committedSize().cores; got != 4 {
		t.Fatalf("replacement charged %d cores, want 4", got)
	}
	l.handleJobStarted(startedMsg(mnt.gotNames[0], "cpu-cores-1"))
	if got := l.committedSize().cores; got != 4 {
		t.Errorf("a delayed start of the first runner resized the replacement to %d cores, want 4", got)
	}
	close(gates[1])
	l.wg.Wait()
}

// Review round 4 (#192): the size a runner is charged is the one that passed
// admission, not a later read of a probe snapshot the capacity reporter may
// have replaced in between.
func TestChargeIsTheAdmittedSize(t *testing.T) {
	probe := &swapProbe{res: hostOf(8)} // budget 7 cores at reserve 10
	gate := make(chan struct{})
	l := New(&fakeSession{}, &recordingMinter{config: "jit"}, &gatedProvisioner{gates: []chan struct{}{gate}}, Config{
		Image: "img", HostProbe: probe, Reserve: 10, MaxRunners: 4,
	})
	// Fill every worker slot so dispatch, once admitted, waits for one. The
	// slots are taken directly, with nothing in flight, only to hold dispatch
	// between admission and charging.
	for range cap(l.sem) {
		l.sem <- struct{}{}
	}
	done := make(chan error, 1)
	go func() {
		done <- l.reconcile(context.Background(), &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
			[]*scaleset.JobAssigned{assigned(1, "job", "cpu-cores-all")})
	}()
	waitFor(t, "admission probe", func() bool { return probe.callCount() >= 1 }) // admission read the 8-core host
	probe.set(hostOf(4))                                                         // budget 3 cores
	l.reactiveCapacity(context.Background())                                     // the reporter replaces the snapshot
	<-l.sem                                                                      // a slot frees: dispatch charges now
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := l.committedSize().cores; got != 7 {
		t.Errorf("charged %d cores, want the 7 that passed admission", got)
	}
	close(gate)
	l.wg.Wait()
}

func init() { runnerNameStamp = func() string { return "r" } }

// jobOfRunner is the assignment job id a minted runner name was made from: the
// name less the "-r<n>" suffix every dispatch adds (#192).
func jobOfRunner(name string) string {
	if i := strings.LastIndex(name, "-r"); i >= 0 {
		return name[:i]
	}
	return name
}

func jobsOfRunners(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = jobOfRunner(n)
	}
	return out
}
