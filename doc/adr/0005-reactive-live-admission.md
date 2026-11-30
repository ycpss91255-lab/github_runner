# 0005 — Reactive live-admission for runner concurrency

> Serves: Invariant 2 — Defaults fall towards safety

- **Status**: Amended (2026-11-29, #170)
- **Date**: 2026-09-03

## Context

Runner concurrency was a frozen number: `deploy/runner-types.sample.yaml` pinned
the CPU type to `concurrency: { mode: fixed, count: 4 }`, and the listener sized
a fixed worker-pool semaphore once at startup. Issue #159's grill concluded that
hand-typing this "roster" cannot manage a host well: the right number depends on
the host's live capacity and on what co-tenants (a research runner, a GitLab
runner, GPU workloads) are doing right now, and it goes stale the moment hardware
or load changes. The operator's steer was explicit: opening a runner slot must be
**dynamic, not hand-maintained** — manual maintenance cannot manage runners.

This ADR records the decision for the CPU/RAM case (#163). GPU/VRAM is a separate,
stricter follow-up (#164): VRAM overshoot is an OOM (the job dies), not a
recoverable slowdown like CPU thrash, so it needs its own tighter band and keeps
the existing device-count path untouched for now.

## Decision

**Admit each job reactively against a live per-resource reading, keeping a
reserve headroom free, so the concurrent-runner count emerges instead of being
configured.**

- **Per-resource reserve.** Before a job starts, every resource (CPU, memory)
  must keep at least `reserve` percent free, checked independently — the scarcest
  resource is the binding constraint (#159 Q1a). Default reserve is **10%**; it is
  the **only operator knob**, and it is **upward-only** (raise it to leave more
  room for co-tenant work; values 1–9 are rejected).
- **No stored N, no per-workload cost table.** The old `count` and the
  `MAX_RUNNERS` operator knob are retired. The one coarse global floor is a
  per-job CPU **footprint of `1/nproc`**, used only to predict a burst.
- **CPU predicted, memory raw.** loadavg lags a burst (just-started jobs are not
  yet in the 1-minute average), so CPU headroom is discounted by
  `(inFlight+1) * footprint`. MemAvailable is instantaneous, so memory is checked
  raw.
- **Far vs near the line.** Far from the reserve, jobs are admitted freely (cheap
  jobs and bursts sail through). Near it, admission serialises: every dispatch
  decision takes one probe, and a runner that does not fit ends the round
  (#192). The message loop keeps polling and the next message or empty poll
  re-probes.
  The near-line margin is not a separate tuned constant — it is one footprint
  wide, implicit in the admission arithmetic.
- **Local admission and reporting.** `admitOne` checks headroom before each
  runner starts. `capacityFor` estimates headroom for local snapshots. Every
  poll advertises the pool bound to GitHub.
- **Safety ceiling, not a roster.** The worker-pool semaphore stays, sized
  internally from the host CPU count — it only bounds goroutines; the reactive
  gate is the real limiter. The operator cannot set it.
- **Fail safe.** A probe error admits (the semaphore backstops; stranding
  acquired work is worse than a brief over-admit) and reports a conservative
  local capacity estimate of 1. Admission never blocks the
  message loop (#192), so shutdown cannot hang on a full host. A runner is
  charged the largest declaration among the known not-yet-started assignments
  (the default job when none), and `JobStarted` replaces that charge with the
  started job's real declaration.
- **Go decides, bash reads.** The admission decision lives in the Go listener
  (ADR-0003 already scopes "the concurrency pool / capacity" to Go). The host
  reading is a thin shell-out, `listener/host-probe.sh`, emitting `loadavg1 /
  nproc / mem_total_kb / mem_available_kb`; Go holds only the numbers and the
  arithmetic.

Empty `concurrency` therefore means reactive (dynamic by default). A GPU type opts
into device-count sizing with an explicit `mode: auto`.

## Alternatives

- **Predictive precompute-N.** Compute N up front from host capacity ÷ per-job
  cost and run a fixed pool. Rejected: it needs a per-workload cost table that is
  exactly the hand-maintenance the operator ruled out, and N goes stale on any
  change.
- **Single blended utilisation metric** (e.g. keep overall utilisation ≤ 90%).
  Rejected: it hides a single saturated resource — a job could exhaust memory
  while "overall" still looks fine.
- **A coarse single global per-job reservation** debited on admit. Kept only as a
  possible future refinement; the per-resource live check plus the `1/nproc`
  footprint covers the burst case without another maintained number.

## Consequences

- The coarse `1/nproc` footprint can under-admit genuinely cheap jobs on
  small-core hosts (they are treated as ~one core each). A future measured /
  adaptive refinement can tighten the footprint; it is not load-bearing today.
- Near the line a shortfall is retried on the next message or poll rather than
  immediately (back-pressure). Not dispatching only happens when the host is
  actually full, where running more would make every job slower.
- An idle runner holds at most the largest known declaration until its
  `JobStarted` arrives, so the host can briefly be over-reserved (#192).
- A co-tenant that grows *after* admission can briefly cross the reserve; reactive
  admission corrects on the next decision, and ephemeral jobs finish and
  self-heal, so the breach is a tolerated transient.
- Reduced surface to maintain: one policy (reserve %) instead of a per-host,
  per-type roster.

## Amendment

2026-11-29, #170: the `1/nproc` footprint and its `(inFlight+1)` discount are
replaced by declared job cores, recorded in ADR-0006. A job declares
`cpu-cores-<N>` or `cpu-cores-all` in runs-on, no label costs 1 core, and the
committed cores must fit `floor(nproc * (1 - reserve))`. The rest of this
record stands.

## References

- #159 (derive host concurrency), #163 (this change), epic #165; follow-up #164
  (reactive GPU/VRAM, stricter band).
- ADR-0003 (Go/bash boundary): admission in Go, `/proc` reading in bash.
- `listener/hostprobe.go`, `listener/host-probe.sh`, `listener/listener.go`
  (`capacityFor`, `admitOne`, `reconcile`, `resolveBound`).
