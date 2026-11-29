package listener

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// Resource names a host resource that reactive admission gates on. Each is
// checked independently: a job is admitted only when every resource keeps at
// least the reserve headroom free (#163).
type Resource string

const (
	ResourceCPU Resource = "cpu"
	ResourceMem Resource = "mem"
)

// HostResources is a single live reading of the host's free headroom per
// resource (a fraction in [0,1]; 1.0 = fully free), plus Cores and MemGB: the
// host's core count and total memory in GiB, the units jobs declare their size
// in (ADR-0006).
type HostResources struct {
	Free  map[Resource]float64
	Cores float64
	MemGB float64
}

// CommandHostProbe is the production HostProbe: it reads raw /proc figures from
// a thin shell-out (ADR-0003 -- host inspection is bash's job) and computes the
// free-headroom fractions in Go. The command prints `key value` lines:
//
//	loadavg1 1.24
//	nproc 8
//	mem_available_kb 5928000
//	mem_total_kb 8192000
//
// From these Go derives CPU free = 1 - loadavg1/nproc (clamped to [0,1]),
// memory free = mem_available/mem_total, and total memory in GiB.
type CommandHostProbe struct {
	// Name is the probe command; there is no default (wired to host-probe.sh).
	Name string
	// Args are its arguments.
	Args []string
	// Timeout bounds the probe call; defaults to 5s.
	Timeout time.Duration
}

// Probe runs the probe command once and returns the current host headroom. It
// is called once per admission decision (unlike DeviceDetector's call-once
// sizing).
func (p CommandHostProbe) Probe(ctx context.Context) (HostResources, error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, err := exec.CommandContext(cctx, p.Name, p.Args...).Output()
	if err != nil {
		return HostResources{}, err
	}

	vals := make(map[string]float64)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return HostResources{}, fmt.Errorf("host-probe: malformed line %q", line)
		}
		v, perr := strconv.ParseFloat(fields[1], 64)
		if perr != nil {
			return HostResources{}, fmt.Errorf("host-probe: non-numeric value for %q: %q", fields[0], fields[1])
		}
		vals[fields[0]] = v
	}

	for _, key := range []string{"loadavg1", "nproc", "mem_available_kb", "mem_total_kb"} {
		if _, ok := vals[key]; !ok {
			return HostResources{}, fmt.Errorf("host-probe: missing required key %q", key)
		}
	}
	nproc, memTotal := vals["nproc"], vals["mem_total_kb"]
	if nproc <= 0 || memTotal <= 0 {
		return HostResources{}, fmt.Errorf("host-probe: nproc (%v) and mem_total_kb (%v) must be positive", nproc, memTotal)
	}

	return HostResources{
		Free: map[Resource]float64{
			ResourceCPU: clamp01(1 - vals["loadavg1"]/nproc),
			ResourceMem: vals["mem_available_kb"] / memTotal,
		},
		Cores: nproc,
		MemGB: memTotal / (1024 * 1024),
	}, nil
}

// Binding returns the scarcest resource and its free fraction -- the constraint
// that gates admission -- for logging which resource is binding (#159 Q1a).
func (h HostResources) Binding() (Resource, float64) {
	var res Resource
	free := math.Inf(1)
	for r, f := range h.Free {
		if f < free {
			res, free = r, f
		}
	}
	return res, free
}

// The runs-on labels a job declares its size with (ADR-0006): cpu-cores-<N> or
// cpu-cores-all, and optionally ram-gb-<N> or ram-gb-all.
const (
	coresLabelPrefix = "cpu-cores-"
	ramLabelPrefix   = "ram-gb-"
	// defaultGBPerCore is the RAM a job holds per declared core when it
	// declares no ram-gb-*: the ratio of GitHub's larger runners and the ARC
	// classes (4 cores / 16 GB).
	defaultGBPerCore = 4
)

// jobSize is a job's declared cost: cores and GiB.
type jobSize struct {
	cores, gb int64
}

// defaultJob is the size of a job that declares nothing, and the size the
// capacity advertised ahead of an assignment assumes.
var defaultJob = jobSize{cores: 1, gb: defaultGBPerCore}

// plus is the size of both jobs together.
func (s jobSize) plus(o jobSize) jobSize {
	return jobSize{cores: s.cores + o.cores, gb: s.gb + o.gb}
}

// times is the size of n jobs of this size.
func (s jobSize) times(n int64) jobSize {
	return jobSize{cores: n * s.cores, gb: n * s.gb}
}

// declared returns the largest value among labels with the given prefix:
// "all" (and any N above the budget) is the budget, unreadable values are
// skipped, and ok is false when nothing usable was declared. Labels match
// case-insensitively, as GitHub routes them.
func declared(labels []string, prefix string, budget int) (n int, ok bool) {
	for _, label := range labels {
		v, has := strings.CutPrefix(strings.ToLower(label), prefix)
		if !has {
			continue
		}
		val := budget
		if v != "all" {
			parsed, err := strconv.Atoi(v)
			if err != nil || parsed < 1 {
				continue
			}
			val = min(parsed, budget)
		}
		n, ok = max(n, val), true
	}
	return n, ok
}

// jobCores is the CPU cost, in cores, a job declares. No declaration costs 1.
func jobCores(labels []string, budget int) int {
	if n, ok := declared(labels, coresLabelPrefix, budget); ok {
		return n
	}
	return 1
}

// jobRAM is the RAM cost, in GiB, a job declares. No declaration costs
// defaultGBPerCore per declared core; either way it is clamped to the budget.
func jobRAM(labels []string, cores, budget int) int {
	if n, ok := declared(labels, ramLabelPrefix, budget); ok {
		return n
	}
	if cores > budget/defaultGBPerCore {
		return budget
	}
	return cores * defaultGBPerCore
}

// jobSizeOf is the size a job's labels declare, before any host budget
// applies: admitOne and charge clamp it to the host once a probe is known.
func jobSizeOf(labels []string) jobSize {
	cores := jobCores(labels, math.MaxInt32)
	return jobSize{cores: int64(cores), gb: int64(jobRAM(labels, cores, math.MaxInt32))}
}

// coreBudget is how many cores jobs may declare at once: the host's cores less
// the reserve, floored, and never below one so a small host still runs a job.
func coreBudget(h HostResources, reserve float64) int {
	return reserveBudget(h.Cores, reserve)
}

// memBudget is the same for RAM, in GiB.
func memBudget(h HostResources, reserve float64) int {
	return reserveBudget(h.MemGB, reserve)
}

// floatSlack absorbs float rounding in the reserve arithmetic, so a figure that
// is exactly on a boundary (e.g. 0.8 * 10 cores) is not floored one below it.
const floatSlack = 1e-9

// reserveBudget is the whole units of total left once the reserve fraction is
// kept free, floored, and never below one: the shared shape of every
// per-resource budget (cores, RAM GiB, and per-GPU VRAM GiB).
func reserveBudget(total, reserve float64) int {
	return max(1, int(math.Floor(total*(1-reserve)+floatSlack)))
}

// clampSize bounds a declared size to the host's budgets, so a job declaring
// more than the host has holds exactly the whole budget and runs alone.
func clampSize(h HostResources, size jobSize, reserve float64) jobSize {
	return jobSize{
		cores: min(size.cores, int64(coreBudget(h, reserve))),
		gb:    min(size.gb, int64(memBudget(h, reserve))),
	}
}

// admits reports whether a job of the given size may start beside what is
// already committed to running jobs. Its cores and GiB must each fit their
// budget, CPU free from loadavg must still keep the reserve (load the listener
// did not start, and jobs using more than they declare), and so must memory.
// Sizes are committed at dispatch, so a burst is charged at once instead of
// waiting for loadavg to catch up (#163).
func admits(h HostResources, committed, cost jobSize, reserve float64) bool {
	total := committed.plus(cost)
	fits := total.cores <= int64(coreBudget(h, reserve)) && total.gb <= int64(memBudget(h, reserve))
	cpuOK := h.Free[ResourceCPU] >= reserve
	memOK := h.Free[ResourceMem] >= reserve
	return fits && cpuOK && memOK
}

// admitCount returns how many ADDITIONAL default-size jobs fit now, clamped to
// ceiling. A job's declared size is only known once GitHub assigns it, so the
// capacity advertised ahead of that assumes defaultJob; a larger job waits in
// admitOne until it fits.
func admitCount(h HostResources, committed jobSize, reserve float64, ceiling int) int {
	cost := clampSize(h, defaultJob, reserve)
	n := 0
	for n < ceiling && admits(h, committed.plus(cost.times(int64(n))), cost, reserve) {
		n++
	}
	return n
}

// clamp01 bounds x to [0,1] so a transient load spike above the core count
// cannot report negative free CPU.
func clamp01(x float64) float64 {
	switch {
	case x < 0:
		return 0
	case x > 1:
		return 1
	default:
		return x
	}
}
