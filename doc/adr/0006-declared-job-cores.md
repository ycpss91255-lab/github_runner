# 0006 — Jobs declare their CPU cores

> Serves: Invariant 2 — Defaults fall towards safety

- **Status**: Amended (2026-11-29, #175)
- **Date**: 2026-11-29

## Context

ADR-0005 admits CPU jobs against live headroom and charges every job one
`1/nproc` footprint, so an idle 8-core host admits a whole-host job on almost
every core. base's bats-unit shards each run `jobs=nproc`, so a cyc-nuc ends up
oversubscribed many times over, and its kcov coverage shards timed out (#170). Raising `reserve` would
not fix it: the reserve is shared with memory, and the 1/nproc cost still
describes a whole-host shard as one core.

The real cost of a job is known only to the workflow that runs it. The owner
chose (2026-11-29) to let each job declare it.

## Decision

**A CPU job declares its cost in cores with one runs-on label, and the listener
charges that declaration against a per-host core budget.**

- **Label.** `cpu-cores-<N>` or `cpu-cores-all`, matched case-insensitively. No
  label costs 1 core, so undeclared jobs behave as before. `all`, or an N above
  the budget, costs the whole budget and the job runs alone. Several
  declarations take the largest.
- **Budget.** `floor(nproc * (1 - reserve))`, at least 1. Examples: 7 on a
  cyc-nuc (8 cores, reserve 10), 19 on ada2000's cpu type (28, reserve 30), 28 on
  kai (32).
- **Admission.** A job starts only while the committed cores plus its own fit
  the budget, loadavg CPU free is at least `reserve` (load the listener did not
  start, and jobs using more than they declare), and memory free is at least
  `reserve`.
- **Committed at dispatch.** A job's cores are charged when its runner is
  dispatched and released when it exits, so a burst is counted at once and
  loadavg lag no longer matters for listener-started work. This replaces the
  `(inFlight+1) * 1/nproc` discount of ADR-0005.
- **Routing.** A job's runs-on labels must be a subset of the scale set's, so
  every cpu scale set carries `cpu-cores-1`, `cpu-cores-2`, `cpu-cores-4`,
  `cpu-cores-8` and `cpu-cores-all` in `runner-types.yaml`. GitHub fixes a
  scale set's labels at creation (an update is accepted but ignored), so a new
  label means recreating each host's set while it is idle.
- **Capacity.** The capacity advertised before GitHub assigns a job assumes the
  default cost of 1, because a job's labels are known only once it is assigned.
  A larger job is not admitted on that round and is retried on the next message (#192). The
  default size is clamped to the host budgets like any other, so a host whose
  RAM budget is under 4 GB still advertises one slot (#177).

Everything else in ADR-0005 stands: `reserve` is the only host knob, the
internal safety ceiling, fail-safe probing, and Go deciding
while bash reads `/proc`.

## Alternatives

- **Per-host `max_jobs` cap (option a).** Rejected by the owner: it is the
  hand-maintained roster ADR-0005 retired, and one number cannot serve both
  whole-host shards and two-core lint jobs.
- **Raise `reserve` per host.** Rejected: the reserve is shared with memory, so
  starving CPU admission also starves memory-light hosts (ada2000).
- **Acquire only the jobs that fit.** Filtering `JobAvailable` by declared cost
  would leave unfitted jobs for other hosts, but it is unproven how GitHub
  re-offers an unacquired job across same-labelled scale sets. Kept as a later
  refinement once measured.
- **Infer cost from the job name.** Rejected: names are free text owned by
  every repo, and a label is already the routing contract.

## Consequences

- Workflows own their cost declaration. A job that under-declares still meets
  the loadavg check, so the host degrades rather than collapses.
- A runner is minted for one assignment but GitHub may give it a different
  queued job. Until `JobStarted` arrives, committed cores are a pessimistic
  estimate (the largest known declaration per runner); after it, each runner
  is charged the job it really took, matched by its JIT runner name, not by the
  assignment it was minted for (#192).
- Head-of-line: within one batch a large job that does not fit ends the round;
  later messages re-probe, so smaller jobs behind it start once it fits or the
  budget frees (#192).
- A runner is minted before its job is known, so it is charged the largest
  declared size among the known not-yet-started assignments (the default job
  when none). `JobStarted` names the runner and the job it took; the charge
  becomes that job's declared size, clamped to the budget. A `JobStarted` for a
  runner the listener does not hold leaves every charge unchanged and is
  logged; its job still leaves the known assignments, since it is no longer
  waiting for a runner. A GPU runner keeps its card and is re-attributed
  there, clamped to the budget stored for that card.
- One ledger owns the charge lifecycle (known assignment, runner charged,
  started, exited). Committed totals are sums over the held runners, not
  counters; a started or completed job id cannot return to the known
  assignments while it is among the most recent 4096 retired ids (older ones
  are forgotten, bounding memory); a runner name already held is refused; an exit releases only
  its own record. The result does not depend on the order these events
  arrive in (#192).
- Each dispatch mints a runner name of its own (the job id plus a per-dispatch
  suffix), so a `JobStarted` for an earlier runner of a redelivered assignment
  never names its replacement. A CPU runner is charged the size that passed
  admission and keeps that probe's budget for the later clamp (#192).
- The label set on every cpu scale set is part of the routing contract. A new
  `cpu-cores-<N>` value needs adding to `runner-types.yaml` and each host's
  scale set recreated before workflows use it.

## Amendment

2026-11-29, #175: RAM is declared too. A job's RAM defaults to 4 GB per
declared core (the ratio of GitHub's larger runners and the ARC classes) and
can be set with `ram-gb-<N>` or `ram-gb-all`. Each host has a second budget,
`floor(mem_gib * (1 - reserve))`, and a job is admitted only while both its
cores and its GB fit. The label values are powers of two: `cpu-cores-1` to
`-64` plus `-96`, and `ram-gb-1` to `-2048`, each with `all`; a scale set
accepts all of them (tested with a throwaway set). The default size, and the
size assumed by advertised capacity, is 1 core and 4 GB.

## References

- #170 (this change); ADR-0005 (amended by this record); #163.
- `listener/hostprobe.go` (`jobCores`, `coreBudget`, `admits`, `admitCount`),
  `listener/listener.go` (`reconcile`, `admitOne`, `charge`, `capacityFor`),
  `listener/scalesetadmin.go` (`SyncScaleSetLabels`).
