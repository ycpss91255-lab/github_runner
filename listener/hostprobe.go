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
// resource (a fraction in [0,1]; 1.0 = fully free), plus Cores: the host's core
// count, the unit jobs declare their CPU cost in (ADR-0006).
type HostResources struct {
	Free  map[Resource]float64
	Cores float64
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
// memory free = mem_available/mem_total, and Footprint = 1/nproc.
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

// coresLabelPrefix starts the runs-on label a job declares its CPU cost with
// (ADR-0006): cpu-cores-<N> or cpu-cores-all.
const coresLabelPrefix = "cpu-cores-"

// jobCores is the CPU cost, in cores, a job declares through its runs-on
// labels. No declaration (or an unreadable one) costs 1 core; "all" and any N
// above the budget cost the whole budget; several declarations take the
// largest. Labels match case-insensitively, as GitHub routes them.
func jobCores(labels []string, budget int) int {
	cost := 0
	for _, label := range labels {
		v, ok := strings.CutPrefix(strings.ToLower(label), coresLabelPrefix)
		if !ok {
			continue
		}
		n := budget
		if v != "all" {
			parsed, err := strconv.Atoi(v)
			if err != nil || parsed < 1 {
				continue
			}
			n = min(parsed, budget)
		}
		cost = max(cost, n)
	}
	if cost == 0 {
		return 1
	}
	return cost
}

// coreBudget is how many cores jobs may declare at once: the host's cores less
// the reserve, floored, and never below one so a small host still runs a job.
func coreBudget(h HostResources, reserve float64) int {
	return max(1, int(math.Floor(h.Cores*(1-reserve)+1e-9)))
}

// admits reports whether a job costing cost cores may start beside the cores
// already committed to running jobs. The declared cores must fit the budget;
// CPU free from loadavg must still keep the reserve, which catches load the
// listener did not start and jobs that use more than they declare; memory must
// keep the reserve. Committed cores are counted at dispatch, so a burst is
// charged at once instead of waiting for loadavg to catch up (#163).
func admits(h HostResources, committed, cost int, reserve float64) bool {
	fits := committed+cost <= coreBudget(h, reserve)
	cpuOK := h.Free[ResourceCPU] >= reserve
	memOK := h.Free[ResourceMem] >= reserve
	return fits && cpuOK && memOK
}

// admitCount returns how many ADDITIONAL one-core jobs fit now, clamped to
// ceiling. A job's declared size is only known once GitHub assigns it, so the
// capacity advertised ahead of that assumes the default cost; a larger job
// waits in admitOne until its cores fit.
func admitCount(h HostResources, committed int, reserve float64, ceiling int) int {
	n := 0
	for n < ceiling && admits(h, committed+n, 1, reserve) {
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
