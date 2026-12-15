package listener

import (
	"context"
	"math"
	"sync"
	"testing"
)

// stubGPUProbe injects a fixed per-GPU VRAM reading (or error), the GPUProbe
// analog of stubProbe.
type stubGPUProbe struct {
	gpus []GPU
	err  error
}

func (s stubGPUProbe) Probe(context.Context) ([]GPU, error) { return s.gpus, s.err }

// switchGPUProbe returns whatever reading it currently holds; a test swaps it
// to make a probe that worked start failing (the fail-safe path).
type switchGPUProbe struct {
	mu   sync.Mutex
	gpus []GPU
	err  error
}

func (p *switchGPUProbe) Probe(context.Context) ([]GPU, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gpus, p.err
}

func (p *switchGPUProbe) set(gpus []GPU, err error) {
	p.mu.Lock()
	p.gpus, p.err = gpus, err
	p.mu.Unlock()
}

// Worked literals for the two GPU models in the fleet (#180): an RTX 5090
// reports 32607 MiB, an RTX 2000 Ada 16380 MiB.
func rtx5090(index int, usedMiB int64) GPU {
	return GPU{Index: index, Minor: index, TotalMiB: 32607, UsedMiB: usedMiB, FreeMiB: 32607 - usedMiB}
}

func rtx2000(index int, usedMiB int64) GPU {
	return GPU{Index: index, Minor: index, TotalMiB: 16380, UsedMiB: usedMiB, FreeMiB: 16380 - usedMiB}
}

// CommandGPUProbe reads one `gpu <index> <minor> <total_mib> <used_mib> <free_mib>`
// line per GPU from a thin shell-out (listener/gpu-probe.sh, ADR-0003) and
// returns them as GPUs; Go does the math.
func TestCommandGPUProbeParsesPerGPULines(t *testing.T) {
	stub := writeExec(t, "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 1024 31583\\ngpu 1 0 16380 0 16380\\n'\n")
	gpus, err := CommandGPUProbe{Name: stub}.Probe(context.Background())
	if err != nil {
		t.Fatalf("Probe error: %v", err)
	}
	want := []GPU{
		{Index: 0, Minor: 4, TotalMiB: 32607, UsedMiB: 1024, FreeMiB: 31583},
		{Index: 1, TotalMiB: 16380, UsedMiB: 0, FreeMiB: 16380},
	}
	if len(gpus) != len(want) {
		t.Fatalf("got %d GPUs, want %d: %+v", len(gpus), len(want), gpus)
	}
	for i := range want {
		if gpus[i] != want[i] {
			t.Errorf("gpus[%d] = %+v, want %+v", i, gpus[i], want[i])
		}
	}
}

// Anything the Go side cannot trust is an error, so the listener falls back to
// whole-GPU admission rather than packing jobs on a misread budget.
func TestCommandGPUProbeErrors(t *testing.T) {
	cases := map[string]string{
		"command fails":     "#!/usr/bin/env bash\nexit 1\n",
		"no GPUs":           "#!/usr/bin/env bash\nexit 0\n",
		"too few fields":    "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 1024\\n'\n",
		"too many fields":   "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 1024 31583 9\\n'\n",
		"wrong tag":         "#!/usr/bin/env bash\nprintf 'cpu 0 32607 1024 31583\\n'\n",
		"non-numeric value": "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 N/A 31583\\n'\n",
		"non-numeric index": "#!/usr/bin/env bash\nprintf 'gpu x 4 32607 1024 31583\\n'\n",
		"zero total":        "#!/usr/bin/env bash\nprintf 'gpu 0 4 0 0 0\\n'\n",
		"negative total":    "#!/usr/bin/env bash\nprintf 'gpu 0 4 -1 0 0\\n'\n",
		"negative used":     "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 -1 31583\\n'\n",
		"oversized free":    "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 0 40000\\n'\n",
		"duplicate index":   "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 0 32607\\ngpu 0 0 16380 0 16380\\n'\n",
		"duplicate minor":   "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 0 32607\\ngpu 1 4 16380 0 16380\\n'\n",
		"one bad of two":    "#!/usr/bin/env bash\nprintf 'gpu 0 4 32607 1024 31583\\ngpu 1 0 16380 x 16380\\n'\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			stub := writeExec(t, body)
			if gpus, err := (CommandGPUProbe{Name: stub}).Probe(context.Background()); err == nil {
				t.Errorf("expected an error for %s, got %+v", name, gpus)
			}
		})
	}
}

// A job declares its VRAM with one runs-on label (#180): vram-gb-<N> or
// vram-gb-all. Unlike cpu-cores-*, NO declaration holds the whole GPU (today's
// one-job-per-GPU behaviour). "all" and any N above the budget are the budget,
// several labels take the largest, and matching is case-insensitive.
func TestJobVRAMFromLabels(t *testing.T) {
	const budget = 25
	cases := []struct {
		name   string
		labels []string
		want   int
	}{
		{"no label holds the whole GPU", []string{"self-hosted", "linux", "x64", "gpu", "cuda"}, budget},
		{"declared GiB", []string{"gpu", "vram-gb-8"}, 8},
		{"case-insensitive", []string{"VRAM-GB-4"}, 4},
		{"all takes the budget", []string{"vram-gb-all"}, budget},
		{"above the budget clamps", []string{"vram-gb-64"}, budget},
		{"largest declaration wins", []string{"vram-gb-2", "vram-gb-8", "vram-gb-4"}, 8},
		{"zero is ignored", []string{"vram-gb-0"}, budget},
		{"garbage is ignored", []string{"vram-gb-eight", "vram-gb-", "vram-gb-2x"}, budget},
		{"unsupported sizes are ignored", []string{"vram-gb-3", "vram-gb-24", "vram-gb-2"}, 2},
		{"12 sits between 8 and 16 (#215)", []string{"vram-gb-12"}, 12},
		{"all wins over a numeric label", []string{"vram-gb-8", "VRAM-GB-ALL"}, budget},
		{"garbage beside a value", []string{"vram-gb-x", "vram-gb-2"}, 2},
		{"cpu size labels do not count", []string{"cpu-cores-4", "ram-gb-8"}, budget},
	}
	for _, c := range cases {
		if got := jobVRAM(c.labels, budget); got != c.want {
			t.Errorf("%s: jobVRAM(%v) = %d, want %d", c.name, c.labels, got, c.want)
		}
	}
}

// The VRAM budget of one GPU is its total less the reserve, floored to whole GiB.
func TestVRAMBudget(t *testing.T) {
	cases := []struct {
		name    string
		g       GPU
		reserve float64
		want    int
	}{
		{"RTX 5090 at 20%", rtx5090(0, 0), 0.20, 25},     // 31.84 GiB * 0.8 = 25.47
		{"RTX 2000 Ada at 20%", rtx2000(0, 0), 0.20, 12}, // 15.996 GiB * 0.8 = 12.79
		{"RTX 5090 at 30%", rtx5090(0, 0), 0.30, 22},     // 31.84 * 0.7 = 22.29
		{"exact 10 GiB at 20%", GPU{TotalMiB: 10240}, 0.20, 8},
		{"tiny GPU floors to zero", GPU{TotalMiB: 1024}, 0.20, 0},
	}
	for _, c := range cases {
		if got := vramBudget(c.g, c.reserve); got != c.want {
			t.Errorf("%s: vramBudget = %d, want %d", c.name, got, c.want)
		}
	}
}

// pickGPU returns the first GPU, by index, whose committed VRAM plus the job's
// declaration (clamped to that GPU's budget) fits the budget, and whose live
// free VRAM still keeps the reserve. It returns the GPU index and the GiB to
// charge there.
func TestPickGPU(t *testing.T) {
	const reserve = 0.20
	whole := int64(math.MaxInt32) // what no label / vram-gb-all declares before clamping
	cases := []struct {
		name      string
		gpus      []GPU
		committed map[int]int64
		declared  int64
		wantOK    bool
		wantGPU   int
		wantGB    int64
	}{
		{"idle GPU admits a small job", []GPU{rtx5090(0, 0)}, nil, 8, true, 0, 8},
		{"several jobs share one GPU", []GPU{rtx5090(0, 0)}, map[int]int64{0: 16}, 8, true, 0, 8},
		{"the budget refuses the next", []GPU{rtx5090(0, 0)}, map[int]int64{0: 24}, 8, false, 0, 0},
		{"whole GPU on an idle GPU", []GPU{rtx5090(0, 0)}, nil, whole, true, 0, 25},
		{"whole GPU needs an empty GPU", []GPU{rtx5090(0, 0)}, map[int]int64{0: 1}, whole, false, 0, 0},
		{"live free below the reserve refuses", []GPU{rtx5090(0, 30000)}, nil, 1, false, 0, 0},
		{"live free at the reserve admits", []GPU{{Index: 0, TotalMiB: 10000, UsedMiB: 8000, FreeMiB: 2000}}, nil, 1, true, 0, 1},
		{"the second GPU takes what the first cannot", []GPU{rtx5090(0, 0), rtx5090(1, 0)}, map[int]int64{0: 20}, 8, true, 1, 8},
		{"a busy first GPU is skipped", []GPU{rtx5090(0, 30000), rtx5090(1, 0)}, nil, 4, true, 1, 4},
		{"lowest index first, whatever the order", []GPU{rtx5090(1, 0), rtx5090(0, 0)}, nil, 4, true, 0, 4},
		{"above one GPU's budget is that whole GPU", []GPU{rtx2000(0, 0), rtx5090(1, 0)}, nil, 16, true, 0, 12},
		{"falls through to the larger GPU", []GPU{rtx2000(0, 0), rtx5090(1, 0)}, map[int]int64{0: 4}, 16, true, 1, 16},
		{"zero budget refuses even a whole GPU job", []GPU{{TotalMiB: 1024, FreeMiB: 1024}}, nil, whole, false, 0, 0},
		{"no GPUs", nil, nil, 1, false, 0, 0},
	}
	for _, c := range cases {
		gpu, gb, ok := pickGPU(c.gpus, c.committed, c.declared, reserve)
		if ok != c.wantOK {
			t.Errorf("%s: ok = %v, want %v (gpu %d, gb %d)", c.name, ok, c.wantOK, gpu.Index, gb)
			continue
		}
		if ok && (gpu.Index != c.wantGPU || gb != c.wantGB) {
			t.Errorf("%s: pickGPU = (gpu %d, %d GiB), want (gpu %d, %d GiB)", c.name, gpu.Index, gb, c.wantGPU, c.wantGB)
		}
	}
}

// A job pinned to one GPU gets only that GPU's /dev/nvidia<N> node (least
// privilege); the shared control nodes and anything else stay. -1 (not pinned)
// leaves the list untouched.
func TestGPUDevicesKeepsOnlyTheChosenGPU(t *testing.T) {
	devices := []string{
		"/dev/nvidia0", "/dev/nvidia1:/dev/nvidia1:r", "/dev/nvidia10:/dev/nvidia10:r",
		"/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools", "/dev/nvidia-modeset",
		"/dev/dri/card0",
	}
	got := gpuDevices(devices, 1)
	want := []string{"/dev/nvidia1:/dev/nvidia1:r", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools", "/dev/nvidia-modeset", "/dev/dri/card0"}
	if !equalStrings(got, want) {
		t.Errorf("gpuDevices(.., 1) = %v, want %v", got, want)
	}
	if got := gpuDevices(devices, 0); !equalStrings(got, []string{"/dev/nvidia0", "/dev/nvidiactl", "/dev/nvidia-uvm", "/dev/nvidia-uvm-tools", "/dev/nvidia-modeset", "/dev/dri/card0"}) {
		t.Errorf("gpuDevices(.., 0) = %v", got)
	}
	if got := gpuDevices(devices, -1); !equalStrings(got, devices) {
		t.Errorf("gpuDevices(.., -1) = %v, want the list unchanged", got)
	}
	// The input must not be modified: it is the type's shared Config.Devices.
	if devices[0] != "/dev/nvidia0" || len(devices) != 8 {
		t.Errorf("gpuDevices modified its input: %v", devices)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
