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
// reports it (#180). Index is the nvidia-smi index used for
// NVIDIA_VISIBLE_DEVICES. Minor identifies the /dev/nvidia<N> node.
type GPU struct {
	Index    int
	Minor    int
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
//	gpu <index> <minor> <total_mib> <used_mib> <free_mib>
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

	cmd := exec.CommandContext(cctx, p.Name, p.Args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var gpus []GPU
	indices, minors := make(map[int]bool), make(map[int]bool)
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 6 || fields[0] != "gpu" {
			return nil, fmt.Errorf("gpu-probe: malformed line %q", line)
		}
		var nums [5]int64
		for i, f := range fields[1:] {
			v, perr := strconv.ParseInt(f, 10, 64)
			if perr != nil {
				return nil, fmt.Errorf("gpu-probe: non-numeric value %q in line %q", f, line)
			}
			nums[i] = v
		}
		index, minor := int(nums[0]), int(nums[1])
		total, used, free := nums[2], nums[3], nums[4]
		if nums[0] < 0 || nums[1] < 0 || int64(index) != nums[0] || int64(minor) != nums[1] ||
			total <= 0 || used < 0 || used > total || free < 0 || free > total {
			return nil, fmt.Errorf("gpu-probe: invalid GPU reading %q", line)
		}
		if indices[index] || minors[minor] {
			return nil, fmt.Errorf("gpu-probe: duplicate GPU index or minor in line %q", line)
		}
		indices[index], minors[minor] = true, true
		gpus = append(gpus, GPU{Index: index, Minor: minor, TotalMiB: total, UsedMiB: used, FreeMiB: free})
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
	var largest int
	for _, label := range labels {
		value, ok := strings.CutPrefix(strings.ToLower(label), vramLabelPrefix)
		if !ok {
			continue
		}
		switch value {
		case "all":
			return budget
		case "1", "2", "4", "8", "12", "16", "32", "64", "128":
			gb, _ := strconv.Atoi(value)
			largest = max(largest, gb)
		}
	}
	if largest == 0 {
		return budget
	}
	return min(largest, budget)
}

// floatSlack absorbs rounding at a reserve boundary.
const floatSlack = 1e-9

// vramBudget is the whole GiB left after keeping the reserve free.
func vramBudget(g GPU, reserve float64) int {
	return max(0, int(math.Floor(float64(g.TotalMiB)/1024*(1-reserve)+floatSlack)))
}

// pickGPU returns the lowest-index GPU that can take a job declaring declared
// GiB (clamped to that GPU's budget) beside what is committed there, and the
// GiB to charge on it. A GPU fits when committed plus the clamped declaration
// stays within its budget AND its live free VRAM still keeps the reserve --
// the live check counts processes the listener did not start.
func pickGPU(gpus []GPU, committed map[int]int64, declared int64, reserve float64) (gpu GPU, gb int64, ok bool) {
	sorted := append([]GPU(nil), gpus...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Index < sorted[j].Index })
	for _, g := range sorted {
		budget := int64(vramBudget(g, reserve))
		cost := min(declared, budget)
		if budget == 0 || committed[g.Index]+cost > budget {
			continue
		}
		if float64(g.FreeMiB)/float64(g.TotalMiB)+floatSlack < reserve {
			continue
		}
		return g, cost, true
	}
	return GPU{}, 0, false
}

// gpuNodePattern matches a per-GPU device node (/dev/nvidia<N>), as opposed to
// the shared control nodes (nvidiactl, nvidia-uvm, nvidia-modeset, ...).
var gpuNodePattern = regexp.MustCompile(`^/dev/nvidia([0-9]+)$`)

// gpuDevices returns devices with every per-GPU node other than /dev/nvidia<minor>
// dropped, so a pinned job is handed only its own GPU (least privilege). An
// minor below zero (not pinned) returns the list unchanged. The input is never
// modified: it is the type's shared Config.Devices.
func gpuDevices(devices []string, minor int) []string {
	if minor < 0 {
		return devices
	}
	keep := strconv.Itoa(minor)
	out := make([]string, 0, len(devices))
	for _, d := range devices {
		hostPath, _, _ := strings.Cut(d, ":")
		if m := gpuNodePattern.FindStringSubmatch(hostPath); m != nil && m[1] != keep {
			continue
		}
		out = append(out, d)
	}
	return out
}
