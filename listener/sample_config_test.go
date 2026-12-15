package listener

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// sampleConfigPath is the shipped example runner-type config (#110), kept under
// testdata so it is reachable inside the Go-module test sandbox. It is a
// byte-identical copy of deploy/runner-types.sample.yaml (the operator-facing
// example); a bats drift guard (test/bats/integration/runner_types_config.bats) keeps the
// two in sync. Loading it through the real loader keeps the documented example
// honest -- a schema change that broke the sample would fail here.
func sampleConfigPath(t *testing.T) string {
	t.Helper()
	return filepath.Join("testdata", "runner-types.sample.yaml")
}

// The shipped sample config loads cleanly and contains the concrete GPU type
// (#113) plus a second type (#112), proving the example is valid against the
// authoritative parser.
func TestSampleConfigLoads(t *testing.T) {
	types, err := LoadConfig(sampleConfigPath(t))
	if err != nil {
		t.Fatalf("shipped sample runner-types config failed to load: %v", err)
	}
	if len(types) < 2 {
		t.Fatalf("sample should define at least two runner types, got %d", len(types))
	}
	byName := map[string]RunnerType{}
	for _, rt := range types {
		byName[rt.Name] = rt
	}
	gpu, ok := byName["gpu"]
	if !ok {
		t.Fatal("sample config is missing the concrete gpu runner type (#113)")
	}
	if gpu.ScaleSet == "" || len(gpu.Devices) == 0 || gpu.Image == "" {
		t.Errorf("gpu type under-specified: %+v", gpu)
	}
	if !gpu.Concurrency.VRAMShared() {
		t.Error("gpu type should admit jobs by declared VRAM (mode: vram, #180)")
	}
	if gpu.Concurrency.Reserve != 20 {
		t.Errorf("gpu reserve = %d, want 20 (#180)", gpu.Concurrency.Reserve)
	}
}

// The CPU type references a runner image pinned by a
// sha256 DIGEST, never a floating :latest tag (#122). This is the AFK proof
// that the digest-pin wiring is what the authoritative parser actually loads
// from the shipped sample -- so the documented "no :latest" guarantee can't
// silently regress.
func TestCPUTypeImageIsDigestPinned(t *testing.T) {
	types, err := LoadConfig(sampleConfigPath(t))
	if err != nil {
		t.Fatalf("load sample: %v", err)
	}
	var cpu RunnerType
	for _, rt := range types {
		if rt.Name == "cpu" {
			cpu = rt
		}
	}
	if cpu.Name == "" {
		t.Fatal("sample config is missing the plain CPU runner type (#122)")
	}
	if !strings.Contains(cpu.Image, "@sha256:") {
		t.Errorf("cpu image must be pinned by sha256 digest, got %q", cpu.Image)
	}
	if strings.HasSuffix(cpu.Image, ":latest") || strings.Contains(cpu.Image, ":latest@") {
		t.Errorf("cpu image must not use a floating :latest tag, got %q", cpu.Image)
	}
}

// The GPU type admits jobs by declared VRAM (#180): it attaches the GPU probe,
// not the device detector, so with two GPUs stubbed two whole-GPU jobs fit, and
// the pool's safety ceiling is the host CPU count. No real hardware needed.
func TestGPUTypeVRAMConcurrency(t *testing.T) {
	types, err := LoadConfig(sampleConfigPath(t))
	if err != nil {
		t.Fatalf("load sample: %v", err)
	}
	var gpu RunnerType
	for _, rt := range types {
		if rt.Name == "gpu" {
			gpu = rt
		}
	}
	gp := stubGPUProbe{gpus: []GPU{rtx5090(0, 0), rtx5090(1, 0)}}
	inst := gpu.Instance(InstanceDeps{Detector: stubDetector{count: 2}, GPUProbe: gp})
	if inst.Config.GPUProbe == nil || inst.Config.DeviceDetector != nil {
		t.Fatalf("gpu instance should attach the GPU probe only, got %+v", inst.Config)
	}
	l := New(nil, nil, nil, inst.Config)
	if l.bound != runtime.NumCPU() {
		t.Errorf("GPU pool bound = %d, want runtime.NumCPU() = %d", l.bound, runtime.NumCPU())
	}
	if got := l.capacityFor(0); got != 2 {
		t.Errorf("capacity over two idle GPUs = %d, want 2", got)
	}
}

// A job's runs-on labels must be a subset of the scale set's, so the gpu sample
// lists every allowed vram-gb-* value (#180).
func TestGPUTypeListsVRAMLabels(t *testing.T) {
	types, err := LoadConfig(sampleConfigPath(t))
	if err != nil {
		t.Fatalf("load sample: %v", err)
	}
	for _, rt := range types {
		if rt.Name != "gpu" {
			continue
		}
		have := map[string]bool{}
		for _, l := range rt.Labels {
			have[l] = true
		}
		for _, v := range []string{"1", "2", "4", "8", "12", "16", "32", "64", "128", "all"} {
			if !have["vram-gb-"+v] {
				t.Errorf("gpu labels %v miss vram-gb-%s", rt.Labels, v)
			}
		}
		for _, l := range []string{"self-hosted", "linux", "x64", "gpu", "cuda"} {
			if !have[l] {
				t.Errorf("gpu labels %v lost the routing label %q", rt.Labels, l)
			}
		}
		return
	}
	t.Fatal("sample config is missing the gpu runner type")
}

// GitHub stops dispatching jobs to runners with auto-update disabled once a
// newer runner release has been out for more than 30 days. A stale CPU image
// can still log "Listening for Jobs" while every job stays queued.
func TestCPUTypeImagePinnedToCurrentRunner(t *testing.T) {
	types, err := LoadConfig(sampleConfigPath(t))
	if err != nil {
		t.Fatalf("load sample: %v", err)
	}
	// The published runner-cpu image (actions-runner 2.338.2 + Docker Compose).
	const publishedImage = "ghcr.io/ycpss91255-lab/runner-cpu@sha256:15a5cc68b51769a21e35b641328a6a329a6a9f5533ca7eb42b7b47ba37749934"
	for _, rt := range types {
		if rt.Name == "cpu" {
			if rt.Image != publishedImage {
				t.Errorf("cpu image = %q, want %q", rt.Image, publishedImage)
			}
			return
		}
	}
	t.Fatal("sample config is missing the plain CPU runner type")
}

// The gpu sample pins the published gpu-runner image (actions-runner 2.338.2 +
// docker CLI, Compose and Buildx), not a placeholder digest.
func TestGPUTypeImagePinnedToPublishedImage(t *testing.T) {
	types, err := LoadConfig(sampleConfigPath(t))
	if err != nil {
		t.Fatalf("load sample: %v", err)
	}
	const publishedImage = "ghcr.io/ycpss91255-lab/gpu-runner@sha256:2846d90a90e9e9bc7b4baecd856600445786d9bd2af63297ebd167910e467cd8"
	for _, rt := range types {
		if rt.Name == "gpu" {
			if rt.Image != publishedImage {
				t.Errorf("gpu image = %q, want %q", rt.Image, publishedImage)
			}
			if rt.ScaleSet != "gpu" {
				t.Errorf("gpu scale_set = %q, want the fleet name %q", rt.ScaleSet, "gpu")
			}
			return
		}
	}
	t.Fatal("sample config is missing the gpu runner type")
}
