package listener

import (
	"context"
	"math"
	"testing"
)

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// stubProbe injects a fixed host reading (or error) so admission behaviour can
// be exercised without a real host, the HostProbe analog of stubDetector.
type stubProbe struct {
	res HostResources
	err error
}

func (s stubProbe) Probe(context.Context) (HostResources, error) { return s.res, s.err }

// CommandHostProbe reads raw /proc figures from a thin shell-out (key value
// lines) and computes the free-headroom fractions in Go (ADR-0003): CPU free =
// 1 - loadavg1/nproc, memory free = mem_available/mem_total, and the host's
// core count (the unit jobs declare their cost in). Worked from independent
// literals: load 2.0 on 8 cores -> 0.75 free; 4096000/8192000 KiB -> 0.5 free.
func TestCommandHostProbeParsesProcValues(t *testing.T) {
	stub := writeExec(t, "#!/usr/bin/env bash\nprintf 'loadavg1 2.0\\nnproc 8\\nmem_available_kb 4096000\\nmem_total_kb 8192000\\n'\n")
	p := CommandHostProbe{Name: stub, Args: []string{}}
	h, err := p.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	if got := h.Free[ResourceCPU]; !approxEqual(got, 0.75) {
		t.Errorf("Free[cpu] = %v, want 0.75 (1 - 2.0/8)", got)
	}
	if got := h.Free[ResourceMem]; !approxEqual(got, 0.5) {
		t.Errorf("Free[mem] = %v, want 0.5 (4096000/8192000)", got)
	}
	if !approxEqual(h.Cores, 8) {
		t.Errorf("Cores = %v, want 8 (nproc)", h.Cores)
	}
}

// A failing / absent probe command surfaces an error so the caller can fall
// back to the conservative path rather than trusting a partial reading.
func TestCommandHostProbeErrorsWhenCommandFails(t *testing.T) {
	stub := writeExec(t, "#!/usr/bin/env bash\nexit 1\n")
	p := CommandHostProbe{Name: stub}
	if _, err := p.Probe(context.Background()); err == nil {
		t.Fatal("expected an error when the probe command exits non-zero")
	}
}

// A reading that is missing a required key, carries a non-numeric value, or
// reports a zero divisor must error rather than silently computing headroom
// from a defaulted zero (which would misjudge admission).
func TestCommandHostProbeErrorsOnMissingOrMalformed(t *testing.T) {
	cases := map[string]string{
		"missing mem keys":  "#!/usr/bin/env bash\nprintf 'loadavg1 1.0\\nnproc 8\\n'\n",
		"non-numeric value": "#!/usr/bin/env bash\nprintf 'loadavg1 x\\nnproc 8\\nmem_available_kb 1\\nmem_total_kb 2\\n'\n",
		"zero nproc":        "#!/usr/bin/env bash\nprintf 'loadavg1 1.0\\nnproc 0\\nmem_available_kb 1\\nmem_total_kb 2\\n'\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			stub := writeExec(t, body)
			p := CommandHostProbe{Name: stub}
			if _, err := p.Probe(context.Background()); err == nil {
				t.Errorf("expected an error for %s", name)
			}
		})
	}
}

// A job declares its CPU cost in cores with one runs-on label (ADR-0006):
// cpu-cores-<N> or cpu-cores-all. No label (or an unreadable one) costs 1 core,
// "all" and any N above the budget cost the whole budget, and several labels
// take the largest. GitHub labels are case-insensitive, so the match is too.
func TestJobCoresFromLabels(t *testing.T) {
	const budget = 7
	cases := []struct {
		name   string
		labels []string
		want   int
	}{
		{"no label costs one core", []string{"self-hosted", "linux", "x64", "cpu"}, 1},
		{"declared count", []string{"self-hosted", "cpu", "cpu-cores-4"}, 4},
		{"case-insensitive", []string{"CPU-Cores-2"}, 2},
		{"all takes the budget", []string{"cpu-cores-all"}, budget},
		{"above the budget clamps", []string{"cpu-cores-64"}, budget},
		{"zero is ignored", []string{"cpu-cores-0"}, 1},
		{"garbage is ignored", []string{"cpu-cores-four", "cpu-cores-", "cpu-cores-2x"}, 1},
		{"largest declaration wins", []string{"cpu-cores-2", "cpu-cores-4"}, 4},
	}
	for _, c := range cases {
		if got := jobCores(c.labels, budget); got != c.want {
			t.Errorf("%s: jobCores(%v) = %d, want %d", c.name, c.labels, got, c.want)
		}
	}
}

// The core budget is the share of the host the reserve leaves to jobs, floored
// to whole cores and never below one, so a tiny host still runs a job.
func TestCoreBudget(t *testing.T) {
	cases := []struct {
		cores, reserve float64
		want           int
	}{
		{8, 0.10, 7},   // cyc-nuc: 7.2 -> 7
		{28, 0.30, 19}, // ada2000 cpu type: 19.6 -> 19
		{32, 0.10, 28}, // kai: 28.8 -> 28
		{1, 0.10, 1},   // floor 0.9 -> clamped to 1
	}
	for _, c := range cases {
		h := HostResources{Cores: c.cores}
		if got := coreBudget(h, c.reserve); got != c.want {
			t.Errorf("coreBudget(cores=%v, reserve=%v) = %d, want %d", c.cores, c.reserve, got, c.want)
		}
	}
}

// admits charges the declared cores against the budget: a job is admitted only
// while the cores already committed plus its own fit, CPU from loadavg keeps
// the reserve (load the listener did not start, and undeclared heavy jobs), and
// memory keeps the reserve. On an 8-core host at reserve 0.10 the budget is 7.
func TestAdmitsChargesDeclaredCores(t *testing.T) {
	full := HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8}
	busy := HostResources{Free: map[Resource]float64{ResourceCPU: 0.05, ResourceMem: 1.0}, Cores: 8}
	memTight := HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 0.05}, Cores: 8}
	cases := []struct {
		name            string
		h               HostResources
		committed, cost int
		want            bool
	}{
		{"idle host takes a whole-budget job", full, 0, 7, true},
		{"one-core jobs fill the budget", full, 6, 1, true},
		{"budget full refuses", full, 7, 1, false},
		{"a big job waits for room", full, 4, 4, false},
		{"anything waits behind a whole-budget job", full, 7, 1, false},
		{"loadavg over the line refuses", busy, 0, 1, false},
		{"memory binding refuses", memTight, 0, 1, false},
	}
	for _, c := range cases {
		if got := admits(c.h, c.committed, c.cost, 0.10); got != c.want {
			t.Errorf("%s: admits(committed=%d, cost=%d) = %v, want %v", c.name, c.committed, c.cost, got, c.want)
		}
	}
}

// admitCount reports how many MORE one-core jobs fit (the size of a job GitHub
// has not assigned yet is unknown, so capacity assumes the default cost),
// clamped to the ceiling.
func TestAdmitCountStopsAtBudgetAndCeiling(t *testing.T) {
	full := HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8}
	if got := admitCount(full, 0, 0.10, 100); got != 7 {
		t.Errorf("admitCount idle = %d, want 7", got)
	}
	if got := admitCount(full, 0, 0.10, 3); got != 3 {
		t.Errorf("admitCount clamped to ceiling = %d, want 3", got)
	}
	if got := admitCount(full, 6, 0.10, 100); got != 1 {
		t.Errorf("admitCount one core left = %d, want 1", got)
	}
	if got := admitCount(full, 7, 0.10, 100); got != 0 {
		t.Errorf("admitCount budget full = %d, want 0", got)
	}
}

// Binding names the scarcest resource and its free fraction, for logging which
// resource is the constraint (#159 Q1a).
func TestBindingNamesScarcestResource(t *testing.T) {
	h := HostResources{Free: map[Resource]float64{ResourceCPU: 0.8, ResourceMem: 0.2}}
	r, free := h.Binding()
	if r != ResourceMem || !approxEqual(free, 0.2) {
		t.Errorf("Binding = (%v, %v), want (mem, 0.2)", r, free)
	}
}
