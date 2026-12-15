# 0007 — GPU jobs declare their VRAM

> Serves: Invariant 2 — Defaults fall towards safety

- **Status**: Accepted
- **Date**: 2026-11-29

## Context

The gpu type sized its pool to the GPU count (`mode: auto`, #113): one job per
GPU, whatever the job needs. A lint or a small CUDA test then holds a 32 GB
RTX 5090 alone while other gpu jobs queue. #104 asked for reactive admission
on VRAM, and #80 for several runners on one GPU.

Two facts shape the answer. Nothing on the fleet's GPUs can cap a job's VRAM:
the RTX 5090 and the RTX 2000 Ada have no MIG, and MPS or HAMi limit only CUDA
allocations, while Isaac Sim / Kit jobs render through Vulkan. And a VRAM
overshoot is not a slowdown, as CPU oversubscription is, but an out-of-memory
failure of whichever job allocates last.

ADR-0006 already lets a cpu job declare its cores and RAM with a label. The
owner chose (2026-11-29, #180) the same shape for VRAM, backed by a live check
of the GPU.

## Decision

**A gpu job declares its VRAM with one runs-on label, the listener charges it
against a per-GPU budget, checks the GPU's live free VRAM, and pins the job to
the GPU it chose.**

- **Mode.** A runner type opts in with `concurrency: mode: vram`. Its
  `reserve` defaults to 20 and is upward-only with a floor of 20, stricter
  than the cpu default and floor of 10. `mode: auto` stays valid.
- **Label.** `vram-gb-<N>` (1, 2, 4, 8, 12, 16 ... 64, 128) or `vram-gb-all`, matched
  case-insensitively. When several labels are set, the largest wins. A job
  without a VRAM label keeps the whole GPU. An N above a GPU's budget takes
  that whole GPU.
- **Budget.** Per GPU, `floor(vram_total_gib * (1 - reserve / 100))`:
  25 GiB on an RTX 5090 (32607 MiB) and 12 GiB on an RTX 2000 Ada (16380 MiB)
  at reserve 20. A zero budget admits no jobs.
- **Admission.** The listener picks the lowest-index GPU where the VRAM
  committed to running jobs plus the job's declaration fits the budget AND the
  live free VRAM (`nvidia-smi`) is still at least `reserve`. The live check
  counts processes the listener did not start. One GPU hosts several jobs
  while their declarations fit. While no GPU fits, the round ends after one probe and the next
  message re-probes (ADR-0005, #192). A runner is placed and charged by the
  largest VRAM declared among the known not-yet-started assignments, and
  `JobStarted` adjusts the charge to the started job's declaration on the same
  card.
- **Charge.** VRAM is charged after the worker slot is acquired and the
  context checked (the #177 ordering), and released when the job exits or on
  any failure path before it starts.
- **Pinning.** The job is handed only the chosen GPU’s `/dev/nvidia<minor>` (plus
  the shared control nodes such as `nvidiactl` and `nvidia-uvm`) and
  `--env NVIDIA_VISIBLE_DEVICES=<index>`. The probe reports both values. The
  environment override is required because the GPU image defaults to
  `NVIDIA_VISIBLE_DEVICES=all`.
- **Fail-safe.** If the probe fails, admission falls back to whole-GPU, one job
  per GPU, over the last good GPU list: only a GPU with nothing committed takes
  a job, charged its whole budget. With no reading ever, one job runs on the
  host at a time, unpinned. It retains the host-wide reservation until exit,
  including if the probe recovers.
- **Peak VRAM.** `provision-job.sh` samples the chosen GPU's used VRAM while
  the job runs and writes `gpu_index`, `vram_charged_gb`,
  `gpu_used_peak_mib` and `vram_peak_scope=whole_gpu` to the job's ledger
  record (ADR-0002). The sampler leaves the peak empty if no sample succeeds.
  Unpinned fallback jobs record `vram_peak_scope=unavailable`.
- **Boundary.** `listener/gpu-probe.sh` only reads
  GPU index, device minor and memory counters via `nvidia-smi`. Go computes
  budgets and selects devices (ADR-0003).

## Alternatives

- **Keep one job per GPU (`mode: auto`).** Safe, but wastes most of a large
  GPU on small jobs; it remains available.
- **Live free VRAM alone, no declaration (#104's first shape).** VRAM is
  allocated after a job starts, so a burst of jobs admitted against an idle
  GPU would all fit the reading and then OOM together. Declarations charged
  at dispatch close that window; the live check stays as the second guard.
- **Hard limits (MIG, MPS, HAMi).** No MIG on the fleet's GPUs, and MPS/HAMi
  limit only CUDA, not Vulkan rendering. Rejected for now.
- **Per-process VRAM attribution for the peak.** `--query-compute-apps` misses
  Vulkan/graphics contexts and container PIDs would need mapping to jobs, so
  the recorded peak is the whole GPU's.

## Consequences

- Workflows own their VRAM declaration, and nothing enforces it: a job using
  more than it declared can push a neighbour into OOM. The live reserve check
  catches drift before the next job starts, not during a running one.
- Jobs on one GPU share its compute, so each runs slower than alone.
- Isaac Sim jobs still need `pid: host` (#80), which this does not provide.
- `gpu_used_peak_mib` is the peak for the whole GPU while the job ran. Even an
  otherwise idle GPU can have driver or display usage.
- The vram-gb labels are part of the gpu scale set's routing contract, so
  adding them means recreating each host's gpu set while it is idle
  (ADR-0006).
- A spare runner with no assignment yet is charged the whole GPU, because its
  labels are unknown until GitHub assigns a job.

## References

- #180 (this change); #104 (reactive GPU/VRAM admission); #80 (several
  runners on one GPU); ADR-0005; ADR-0006; ADR-0002; ADR-0003.
- `listener/gpuprobe.go` (`CommandGPUProbe`, `jobVRAM`, `vramBudget`,
  `pickGPU`, `gpuDevices`), `listener/listener.go` (`reconcile`, `admitGPU`,
  `vramCapacity`), `listener/ledger.go`, `listener/gpu-probe.sh`,
  `listener/provision-job.sh`, `lib/runner-container.sh`.
