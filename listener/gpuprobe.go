package listener

import (
	"context"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GPU is one live reading of a single GPU's memory, in MiB, as nvidia-smi
// reports it (#180). Index is the nvidia-smi index, the same number as the
// /dev/nvidia<N> node and NVIDIA_VISIBLE_DEVICES value.
type GPU struct {
	Index    int
	TotalMiB int64
	UsedMiB  int64
	FreeMiB  int64
}

// GPUProbe reads every GPU's live memory. Like HostProbe it is called once per
// admission decision. The production implementation is a thin shell-out;
// tests inject a stub.
type GPUProbe interface {
	Probe(ctx context.Context) ([]GPU, error)
}

// CommandGPUProbe is the production GPUProbe: it reads raw per-GPU figures from
// a thin shell-out (listener/gpu-probe.sh, ADR-0003 -- host inspection is
// bash's job) and does the math in Go. The command prints one line per GPU:
//
//	gpu <index> <total_mib> <used_mib> <free_mib>
//
// Any line Go cannot trust, or no GPU at all, is an error, so the listener
// falls back to whole-GPU admission rather than packing jobs on a misread
// budget.
type CommandGPUProbe struct {
	// Name is the probe command; there is no default (wired to gpu-probe.sh).
	Name string
	// Args are its arguments.
	Args []string
	// Timeout bounds the probe call; defaults to 5s.
	Timeout time.Duration
}

// Probe runs the probe command once and returns the current per-GPU reading.
func (p CommandGPUProbe) Probe(ctx context.Context) ([]GPU, error) {
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, err := exec.CommandContext(cctx, p.Name, p.Args...).Output()
	if err != nil {
		return nil, err
	}
	var gpus []GPU
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 5 || fields[0] != "gpu" {
			return nil, fmt.Errorf("gpu-probe: malformed line %q", line)
		}
		var nums [4]int64
		for i, f := range fields[1:] {
			v, perr := strconv.ParseInt(f, 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("gpu-probe: non-numeric value %q in line %q", f, line)
			}
			nums[i] = v
		}
		if nums[0] < 0 || nums[1] <= 0 {
			return nil, fmt.Errorf("gpu-probe: bad index or total in line %q", line)
		}
		gpus = append(gpus, GPU{Index: int(nums[0]), TotalMiB: nums[1], UsedMiB: nums[2], FreeMiB: nums[3]})
	}
	if len(gpus) == 0 {
		return nil, fmt.Errorf("gpu-probe: no GPUs reported")
	}
	return gpus, nil
}

// vramLabelPrefix is the runs-on label a gpu job declares its VRAM with
// (#180): vram-gb-<N> or vram-gb-all.
const vramLabelPrefix = "vram-gb-"

// wholeGPU is the declaration of a job that holds a whole GPU: no vram-gb
// label, or vram-gb-all, before any GPU's budget clamps it.
const wholeGPU = int64(math.MaxInt32)

// jobVRAM is the VRAM, in GiB, a job declares, clamped to budget. Unlike
// cpu-cores-*, NO declaration holds the whole budget: an undeclared gpu job
// keeps today's one-job-per-GPU behaviour.
func jobVRAM(labels []string, budget int) int {
	if n, ok := declared(labels, vramLabelPrefix, budget); ok {
		return n
	}
	return budget
}

// vramBudget is how many GiB jobs may declare at once on one GPU: its total
// less the reserve, floored, and never below one.
func vramBudget(g GPU, reserve float64) int {
	totalGiB := float64(g.TotalMiB) / 1024
	return max(1, int(math.Floor(totalGiB*(1-reserve)+1e-9)))
}

// pickGPU returns the lowest-index GPU that can take a job declaring declared
// GiB (clamped to that GPU's budget) beside what is committed there, and the
// GiB to charge on it. A GPU fits when committed plus the clamped declaration
// stays within its budget AND its live free VRAM still keeps the reserve --
// the live check counts processes the listener did not start.
func pickGPU(gpus []GPU, committed map[int]int64, declared int64, reserve float64) (gpu int, gb int64, ok bool) {
	sorted := append([]GPU(nil), gpus...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Index < sorted[j].Index })
	for _, g := range sorted {
		budget := int64(vramBudget(g, reserve))
		cost := min(declared, budget)
		if committed[g.Index]+cost > budget {
			continue
		}
		if float64(g.FreeMiB)/float64(g.TotalMiB)+1e-9 < reserve {
			continue
		}
		return g.Index, cost, true
	}
	return 0, 0, false
}

// gpuNodePattern matches a per-GPU device node (/dev/nvidia<N>), as opposed to
// the shared control nodes (nvidiactl, nvidia-uvm, nvidia-modeset, ...).
var gpuNodePattern = regexp.MustCompile(`^/dev/nvidia([0-9]+)$`)

// gpuDevices returns devices with every per-GPU node other than /dev/nvidia<idx>
// dropped, so a pinned job is handed only its own GPU (least privilege). An
// idx below zero (not pinned) returns the list unchanged. The input is never
// modified: it is the type's shared Config.Devices.
func gpuDevices(devices []string, idx int) []string {
	if idx < 0 {
		return devices
	}
	keep := strconv.Itoa(idx)
	out := make([]string, 0, len(devices))
	for _, d := range devices {
		if m := gpuNodePattern.FindStringSubmatch(d); m != nil && m[1] != keep {
			continue
		}
		out = append(out, d)
	}
	return out
}
