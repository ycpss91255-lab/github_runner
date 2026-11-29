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
	// 8192000 KiB / 1024 / 1024 = 7.8125 GiB, the unit ram-gb-* declares in.
	if !approxEqual(h.MemGB, 7.8125) {
		t.Errorf("MemGB = %v, want 7.8125 (8192000 KiB)", h.MemGB)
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

// A job declares its RAM in GB with ram-gb-<N> or ram-gb-all (ADR-0006). No
// declaration costs 4 GB per declared core, the ratio of GitHub's larger
// runners and the ARC classes, so an undeclared one-core job holds 4 GB. "all"
// and any N above the budget cost the whole budget; several take the largest.
func TestJobRAMFromLabels(t *testing.T) {
	const budget = 57
	cases := []struct {
		name   string
		labels []string
		cores  int
		want   int
	}{
		{"no label: 4 GB per core", []string{"cpu"}, 1, 4},
		{"no ram label scales with cores", []string{"cpu-cores-4"}, 4, 16},
		{"declared", []string{"ram-gb-8"}, 1, 8},
		{"declared below the default wins", []string{"cpu-cores-8", "ram-gb-2"}, 8, 2},
		{"case-insensitive", []string{"RAM-GB-16"}, 1, 16},
		{"all takes the budget", []string{"ram-gb-all"}, 1, budget},
		{"above the budget clamps", []string{"ram-gb-1024"}, 1, budget},
		{"default above the budget clamps", nil, 32, budget},
		{"zero and garbage are ignored", []string{"ram-gb-0", "ram-gb-x"}, 2, 8},
		{"largest declaration wins", []string{"ram-gb-4", "ram-gb-32"}, 1, 32},
	}
	for _, c := range cases {
		if got := jobRAM(c.labels, c.cores, budget); got != c.want {
			t.Errorf("%s: jobRAM(%v, cores=%d) = %d, want %d", c.name, c.labels, c.cores, got, c.want)
		}
	}
}

func TestJobSizeOfCPUAllDefaultsRAM(t *testing.T) {
	host := HostResources{Cores: 8, MemGB: 64}
	if got, want := clampSize(host, jobSizeOf([]string{"cpu-cores-all"}), 0.10), (jobSize{7, 57}); got != want {
		t.Errorf("cpu-cores-all size = %+v, want %+v", got, want)
	}
}

// The RAM budget mirrors the core budget: total GB less the reserve, floored,
// never below one.
func TestMemBudget(t *testing.T) {
	cases := []struct {
		gb, reserve float64
		want        int
	}{
		{30, 0.10, 27},   // cyc-nuc: 27.0
		{61, 0.30, 42},   // ada2000 cpu type: 42.7 -> 42
		{123, 0.10, 110}, // kai: 110.7 -> 110
		{0.5, 0.10, 1},   // tiny host clamps to 1
	}
	for _, c := range cases {
		if got := memBudget(HostResources{MemGB: c.gb}, c.reserve); got != c.want {
			t.Errorf("memBudget(gb=%v, reserve=%v) = %d, want %d", c.gb, c.reserve, got, c.want)
		}
	}
}

// admits charges declared cores and GB against both budgets: a job is admitted
// only while what is committed plus its own size fits each budget, and the live
// CPU and memory reserves still hold. On an 8-core, 64 GB host at reserve 0.10
// the budgets are 7 cores and 57 GB.
func TestAdmitsChargesDeclaredSize(t *testing.T) {
	full := HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}
	busy := HostResources{Free: map[Resource]float64{ResourceCPU: 0.05, ResourceMem: 1.0}, Cores: 8, MemGB: 64}
	memTight := HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 0.05}, Cores: 8, MemGB: 64}
	cases := []struct {
		name            string
		h               HostResources
		committed, cost jobSize
		want            bool
	}{
		{"idle host takes a whole-host job", full, jobSize{}, jobSize{7, 57}, true},
		{"one-core jobs fill the core budget", full, jobSize{6, 24}, jobSize{1, 4}, true},
		{"core budget full refuses", full, jobSize{7, 28}, jobSize{1, 4}, false},
		{"a big job waits for cores", full, jobSize{4, 16}, jobSize{4, 16}, false},
		{"RAM budget binds before cores", full, jobSize{1, 32}, jobSize{1, 32}, false},
		{"RAM just fits", full, jobSize{1, 25}, jobSize{1, 32}, true},
		{"loadavg over the line refuses", busy, jobSize{}, jobSize{1, 4}, false},
		{"memory reserve refuses", memTight, jobSize{}, jobSize{1, 4}, false},
	}
	for _, c := range cases {
		if got := admits(c.h, c.committed, c.cost, 0.10); got != c.want {
			t.Errorf("%s: admits(committed=%v, cost=%v) = %v, want %v", c.name, c.committed, c.cost, got, c.want)
		}
	}
}

// admitCount reports how many MORE default-size jobs (1 core, 4 GB) fit: a
// job's declared size is only known once GitHub assigns it. Clamped to the
// ceiling.
func TestAdmitCountStopsAtBudgetAndCeiling(t *testing.T) {
	full := HostResources{Free: map[Resource]float64{ResourceCPU: 1.0, ResourceMem: 1.0}, Cores: 8, MemGB: 64}
	if got := admitCount(full, jobSize{}, 0.10, 100); got != 7 {
		t.Errorf("admitCount idle = %d, want 7", got)
	}
	if got := admitCount(full, jobSize{}, 0.10, 3); got != 3 {
		t.Errorf("admitCount clamped to ceiling = %d, want 3", got)
	}
	if got := admitCount(full, jobSize{6, 24}, 0.10, 100); got != 1 {
		t.Errorf("admitCount one core left = %d, want 1", got)
	}
	if got := admitCount(full, jobSize{1, 50}, 0.10, 100); got != 1 {
		t.Errorf("admitCount 7 GB left = %d, want 1 (RAM binds)", got)
	}
}

func TestAdmitCountClampsDefaultJobOnSmallHost(t *testing.T) {
	host := HostResources{Free: map[Resource]float64{ResourceCPU: 1, ResourceMem: 1}, Cores: 2, MemGB: 3}
	if got := admitCount(host, jobSize{}, 0.10, 10); got != 1 {
		t.Errorf("admitCount on a small idle host = %d, want 1", got)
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
