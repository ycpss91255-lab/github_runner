# Changelog

All notable user-facing changes to this repo are documented in this file.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/);
versioning follows [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **`vram-gb-12` label** (#215): a gpu job can declare 12 GiB, between 8
  and 16. Two such jobs fit an RTX 5090's 25 GiB budget together, where two
  `vram-gb-16` jobs did not. The gpu sample lists it; a live scale set needs
  its labels synced (`scaleset-admin sync-labels`) before jobs can use it.
- **`status.sh` shows scale-set listener state** (#207): a LISTENERS table
  lists each configured listener type (`${LISTENER_ETC}/<type>.env`) as `up`,
  `paused` (stopped and disabled/masked on purpose) or `down` (stopped while
  enabled), with its running job count. `--host TARGET` (repeatable) and
  `--hosts-file FILE` (or `STATUS_HOSTS_FILE`) probe other hosts over ssh in
  parallel; an unreachable host shows `unreachable`. `--check` also fails on a
  `down` listener or an unreachable host. The state comes from systemd, not
  GitHub, which does not list idle scale-set listeners. `--json` is unchanged.

- **The charged VRAM reaches the gpu job container** (#185): the container
  engine argv carries `RUNNER_VRAM_GB` (the charged GiB, or `unknown` for an
  unpinned fail-safe job) and `RUNNER_VRAM_TOTAL_GB` (the card GiB) when set.
  `RUNNER_VRAM_TOTAL_GB` is delivered only with a known (numeric) budget.
  Neither is written to the JIT env-file; a cpu job gets neither. The
  listener provisioner exports `RUNNER_VRAM_TOTAL_GB` (the pinned card's
  total, floored to whole GiB; empty otherwise). `deploy/README.md` shows how
  a step reads them.
- **GPU jobs declare their VRAM and share a GPU** (ADR-0007, #180): a gpu type
  with `concurrency: mode: vram` admits a job that adds `vram-gb-<N>` or
  `vram-gb-all` to `runs-on` on the first GPU where the committed VRAM plus its
  declaration fits `floor(vram_gib * (1 - reserve / 100))` and the live free VRAM is
  still at least `reserve` (default and minimum 20). Jobs without a VRAM label hold
  the whole GPU. Pinning uses the NVIDIA device minor and runtime index. If `nvidia-smi` fails,
  the listener admits one whole-GPU job per previously detected GPU or one
  unpinned job if no GPU has been detected. The ledger records the charged
  GiB and the sampled whole-GPU peak for pinned jobs. The gpu sample uses
  `mode: vram` and lists powers of two from `vram-gb-1` through
  `vram-gb-128` and `vram-gb-all`. `mode: auto` remains available.
- **CPU jobs declare RAM too** (ADR-0006 amended, #175): RAM defaults to 4 GB
  per declared core, and `ram-gb-<N>` or `ram-gb-all` sets it. The listener
  charges both cores and GB against per-host budgets. The cpu sample type now
  lists `cpu-cores-1` to `-96` and `ram-gb-1` to `-2048`, each with `all`.
- **CPU jobs declare the cores they use** (ADR-0006, #170): add
  `cpu-cores-<N>` or `cpu-cores-all` to `runs-on`. The listener charges those
  cores against `floor(nproc * (1 - reserve))` and starts a job only while
  they fit. No label costs 1 core, and `cpu-cores-all` runs alone. The cpu
  sample type now lists `cpu-cores-1`, `-2`, `-4`, `-8` and `-all`.
- **`scaleset-admin sync-labels`** tries to rewrite a live scale set's labels
  to the config. GitHub keeps the labels a set was created with, so it reads
  them back and fails, naming delete and create, when they did not change;
  labels are compared case-insensitively.
- **Fleet record kept out of the repository.** The record of the deployed
  listener fleet and its restore log names hosts and accounts, so the operator
  keeps it outside the repository; the repo documents only the deploy pattern.
- **Per-type `runner_group` for high-availability scale sets.** A runner type
  may name the GitHub runner group its scale set lives in (`runner_group`,
  optional; empty means `Default`). The listener, `scaleset-admin create`,
  `delete` and `show` resolve that group by name and look the scale set up in
  it only, never across groups, so several hosts can each serve a scale set of
  the same name (for example `cpu`) in their own group with identical labels:
  GitHub's documented failover pattern, where a job is not stranded behind one
  host's stopped listener. An unknown group is an error naming it, a
  `--group` that contradicts the config is an error, the listener's startup
  log names the group, and `script/deploy-listener.sh` defaults `--group` to
  the type's `runner_group` (an explicit override is recorded in the generated
  per-type config). The discrete-env listener path takes `RUNNER_GROUP`.
- **Daily Docker GC of CI residue on listener hosts.** `listener/docker-gc.sh`
  removes runner images of the CI repositories that were pulled by digest,
  are not pinned by any runner-type config and are used by no container, and
  empty `<project>_default` compose networks (at least `github_runner_default`)
  older than 24h. It is a dry run unless `--apply` is passed, and logs one line
  per removal with a restore command. `script/deploy-listener.sh` installs and
  enables `scaleset-listener-gc.timer` (opt out with `--no-docker-gc`, or turn
  it off with `systemctl disable --now scaleset-listener-gc.timer`, which a
  redeploy respects), and teardown removes it. Volumes, builders, the daemon
  build cache, other users' images and GitLab runner objects are never touched;
  reclaiming those needs the host owner's approval.
- **Opt-in Docker check in the self-hosted smoke workflow.** Dispatch
  `selfhosted-smoke.yaml` with `-f docker=true` on a `docker_socket` runner
  type to prove the job reaches the host daemon: `docker run` with same-path
  workspace and `RUNNER_TEMP` mounts, `docker build`, `docker buildx build
  --load`, and a `docker compose run` with a `./` bind mount. The input
  defaults to `false`, and the workflow stays manual-only.
- **Publish a CPU runner image with Docker Compose.**
  `images/runner-cpu.Dockerfile` builds `ghcr.io/ycpss91255-lab/runner-cpu`
  with Docker Compose v5.7.1 and Buildx v0.39.0, both verified by SHA-256.
  On the stock image, `docker compose` failed with "unknown shorthand flag 'f'"
  when passed a Compose file.
- **Same-path work folders for Docker socket jobs.** Socket-enabled runner
  types use a per-job work folder mounted at the same path on the host and in
  the runner. Compose and other sibling containers can bind-mount the checkout.
  Job teardown and orphan cleanup remove the folder, including protected files
  created by containers.

- **Runner types can opt into the host Docker socket.** Set `docker_socket`
  on a trusted type to let its jobs use the host Docker daemon for builds,
  runs, and Compose. This grants root-equivalent host access. The provisioner
  adds the socket target's host GID even for symlinked paths and retains baseline
  container hardening. Socket access defaults to off for every type.
- **Deploy several runner types on one host.** `script/deploy-listener.sh`
  installs a shared systemd template and starts one instance per runner type.
  Each instance has its own 0600 environment file and writable runner state
  tree, and the container reaper defaults to a per-type `RUNNER_MANAGED_BY`
  label value. Deploying the type served by a legacy single-unit listener
  migrates it and reuses its token when the per-type file is absent.
  Deploy selects the type from `--type` or the sole config entry. Scripts
  that previously set `RUNNER_TYPE` to select a type must pass `--type`.
  `script/teardown-listener.sh --type <name>` removes one instance and its
  generated config while keeping the shared installation for other listeners.
  Whole-host teardown removes all generated per-type configs. Replacing the
  shared template restarts the other active listener instances after systemd
  reloads it. The names `work`, `history` and `scaleset-listener` are reserved
  to protect legacy state paths and the legacy environment file. The migration
  guide explains how to retain the legacy history ledger.

- **CI builds and publishes the self-built runner images to ghcr.io.** The new
  `runner images` workflow builds `ghcr.io/ycpss91255-lab/runner-base` and
  `ghcr.io/ycpss91255-lab/gpu-runner`, tagged with the runner version, on a
  GitHub-hosted runner, through `images/build-runner-image.sh` (so the runner
  tarball still passes the strict SEC-5 check) and `images/runner-gpu.Dockerfile`
  (FROM the base by the digest just pushed). It publishes on a push to `main`
  that changes `images/**` and on `workflow_dispatch`, which takes an optional
  `runner_version`. A pull request only builds. Only the publish job holds
  `packages: write`. The job summary prints both digests and the `image:` line
  to pin. Each image carries an `org.opencontainers.image.source` label and a
  signed build provenance attestation. The manual build in `deploy/README.md`
  section 3b remains as the fallback.

- **`script/lint-doc-citations.sh` now reads the `.html` documents under `doc/`.**
  It collected `doc/**/*.md` only, so `doc/arch/` -- an HTML directory by
  convention -- was unchecked, and its `0 violations` said nothing about the one
  document class most prone to the defect the lint exists for: an architecture
  overview describes module layouts, flow steps and category lists, every one of
  which drifts as the code changes, silently, because prose does not fail a
  build. The HTML analogue of a fenced block is skipped the same way --
  `<style>`, `<script>`, `<svg>` (whose coordinate attributes are nothing but
  digits) and `<pre>` -- while an inline `<code>` span is stripped from the line
  rather than excusing it, so a citation beside a code span still counts.

  **What this does and does not buy.** The citation half is now mechanical, and
  it was proved against the real file rather than assumed: a `file:line`
  reference planted in one of `overview.html`'s figcaptions is caught. The count
  half barely reaches that file, and deliberately so -- `COUNT_RE` matches a
  number before a short fixed list of English plural nouns, which fires on "four
  jobs" but not on "23 hooks" and on no zh-TW counting phrase, and `doc/arch/`
  prose is zh-TW. Widening it was considered and rejected: no mechanical rule
  tells "four boundary layers", which describes the figure directly above it and
  changes with that figure, from "five categories of leftovers", which restates a
  list the code owns. That judgement stays with the reviewer, and two tests
  record the boundary so the next reader does not assume otherwise.

- **A scale set can bind to a single repository, which is how a personal repo
  gets a runner.** `--config-url` on `script/deploy-listener.sh` now takes either
  shape -- `https://github.com/<org>` for an organisation, or
  `https://github.com/<owner>/<repo>` for one repository -- and the deploy plan
  names which it resolved to. This worked already and nobody could tell: the
  scale-set client decides scope from path segments alone, nothing in the tooling
  validated the shape, so a repository URL went through by omission. It was also
  undocumented, untested, and the flag was called `--org-url`, which said the
  opposite. Verified against the live service before being claimed: at repository
  scope the handshake completes, reads are served, and the `Default` runner group
  resolves exactly as it does for an organisation. `--org-url` keeps working as
  the former name.

  Worth knowing before pointing a GPU host at a repository: GitHub has **no
  user-account scope**, so one runner serves one personal repo and sharing one
  between several means putting them in the same organisation -- that is the only
  level where "many repos, one runner" exists. Repository scope also has no
  runner groups, so an organisation's per-repo and per-workflow allowlists are
  unavailable, and there is no organisation-level fork-PR approval gate. Host
  exposure is otherwise identical, `docker` group membership being
  root-equivalent either way.

- **The deploy plan says where the scale set will land.** It listed the scale
  set, the labels, the group and the action, but never the organisation or
  repository being acted on -- so a preview of "what happens on GitHub" could not
  be checked against the one thing most worth checking. It now prints a `Target:`
  line with the resolved scope beside it, which matters most for a repository
  target, where naming the wrong one is an easy slip.

### Changed

- **Reactive admission no longer charges `1/nproc` per job** (ADR-0005
  amended): an undeclared job costs one whole core against the core budget,
  so an idle 8-core host still takes 7 of them, but whole-host jobs that say
  `cpu-cores-all` now run one at a time.
- **Instrumented coverage runs in the merge queue, not on PRs.** The kcov
  `coverage` job and the Go coverage floor are skipped on `pull_request` and
  run on `merge_group` and pushes to main; the floor still blocks the merge
  through `ci-rollup`. The `push` trigger is limited to main, since a branch
  push is already covered by its PR run.
- **CI runs in the merge queue.** The `ci` workflow also triggers on
  `merge_group`, so the required `ci-rollup` check reports on the queue's
  merge ref once main requires a merge queue.
- **Sample runner images carry the baseline host tools.** Both sample types in
  `deploy/runner-types.sample.yaml` (and its listener testdata copy) now pin
  the images published with the baseline host tools (#161):
  `ghcr.io/ycpss91255-lab/runner-cpu@sha256:15a5cc68b51769a21e35b641328a6a329a6a9f5533ca7eb42b7b47ba37749934`
  and
  `ghcr.io/ycpss91255-lab/gpu-runner@sha256:2846d90a90e9e9bc7b4baecd856600445786d9bd2af63297ebd167910e467cd8`
  (actions-runner 2.338.2). The fleet runbook records the repin on every
  host, the removal of the classic 5090 runner, and the noisy workdir purge
  after `docker_socket` jobs as a known open item.

- **Sample gpu type pins the published gpu-runner image.** The gpu entry in
  `deploy/runner-types.sample.yaml` now pins
  `ghcr.io/ycpss91255-lab/gpu-runner@sha256:9d37990581dbf3ada886daeb1afca65e1482e0f6d70f83d2e3f9e499c41f933d`
  (actions-runner 2.338.2, docker CLI with Compose and Buildx) instead of a
  placeholder digest. Both sample types use the fleet scale set names `cpu`
  and `gpu` with a commented `runner_group: ci-<host>` line.

- **The sample CPU runner type uses the published runner-cpu image.**
  `deploy/runner-types.sample.yaml` now pins
  `ghcr.io/ycpss91255-lab/runner-cpu@sha256:9e622508b7a16bcc4805f3ace3cc6490935e2a4bddaf2ba43380bbcef7de024f`
  (runner 2.338.2) instead of the stock actions-runner image, so jobs on the
  sample CPU type can run `docker compose`.

### Removed

- **The Codecov upload, and the badge in all four READMEs.** Coverage is already
  a merge gate: `just coverage-gate` measures and enforces the floors in
  `script/coverage-gate.sh`, and a report below one fails the build. The upload
  added nothing to that verdict -- it carried `fail_ci_if_error: false`, so a
  Codecov outage was invisible, and a missing `CODECOV_TOKEN` was equally
  invisible, which is the shape of a step that cannot report its own failure.
  What it did add was a secret to carry and a third-party service on the path
  of a check whose number is already reproducible on a maintainer's machine.

  This follows `ycpss91255-docker/base`, which uses no coverage service at all
  and enforces the same way locally.

  The historical changelog entries that describe the upload are left as they
  are: they record what was true when they were written.

### Fixed

- **Workdir purge no longer floods the listener log** (#213): the first host
  `rm -rf` of a job workdir is expected to fail on files the job wrote as root,
  and its per-file `Permission denied` lines are now discarded. The image-based
  fallback still removes them, and a directory that really survives is still
  reported as `purge: unable to remove work directory`.

- **Shared-GPU admission works again on nvidia-smi 610** (#210): that
  release dropped the `minor_number` query field, so `gpu-probe.sh` failed on
  every call and the gpu listener fell back to one job per GPU, leaving
  `vram-gb-*` jobs queued on an idle card. The probe now queries `pci.bus_id`
  and reads the device minor from `/proc/driver/nvidia/gpus/<bus>/information`.
  A GPU without a readable minor still fails the whole probe (whole-GPU
  fallback). Redeploy the listener scripts to pick it up.

- **`status.sh` no longer reports a false `gate-WEAK` when a GitHub API call
  fails** (#205): `gh api` prints the HTTP error body to stdout before it exits
  non-zero, and `github_fork_pr_approval_policy` / `github_public_dispatch_status`
  passed that body through. Both now return an empty string on any failure, so
  the APPROVAL-GATE column shows `n/a`. `github_runner_status` also no longer
  prints `gh`'s error message into the table.

- **Admission no longer blocks the message loop** (#192): a job that does not
  fit the reactive CPU/RAM budget or any GPU is now denied after one probe
  and the listener keeps polling, instead of waiting inside admission while
  an idle runner held the budget and no later message could free it. The
  next message or empty poll re-probes and dispatches it. `Config.SettleWindow`
  is removed. A new runner is charged the largest size declared among the
  known not-yet-started assignments (the default job when none; for a GPU
  host the largest VRAM declaration picks the card and is charged), and
  `JobStarted` replaces that charge with the started job's declaration
  (same card for VRAM), matched by the JIT runner name, not by the assignment
  the runner was minted for. A `JobStarted` for a runner the listener does not
  hold leaves every charge unchanged and is logged; its job still leaves the
  known assignments. Until it arrives an idle runner holds the larger
  charge, so a mixed batch packs after the jobs start.
  Every message envelope, with or without statistics, now retries admission.
  One `ledger` (`listener/ledger.go`) owns the charge lifecycle of every
  runner: committed cores, GiB and VRAM are sums over the held runners, a
  started or completed job id cannot return to the known assignments while it
  is among the most recent 4096 retired ids, a
  runner name already held is refused, an exit releases only its own record,
  and a runner now gives up its charge before its assignment key can be
  reused. A GPU re-attribution clamps to the budget stored for the pinned
  card even when a later probe omits it. Every dispatch mints a runner name
  of its own (the job id plus a per-dispatch suffix), so a delayed or
  replayed `JobStarted` of an earlier runner cannot resize a replacement, and
  a CPU runner is charged the size that passed admission, with the host
  budget of that same probe kept for the later re-attribution, instead of a
  later read of a probe snapshot the capacity reporter may have replaced.
- **Orphan reaping works again** (#186): since #168 the listener unit set
  `HOME` to the runner home itself, so the SEC-3 guard (RUNNER_HOME must not
  equal HOME) refused every orphan sweep and stranded containers and `jit-*`
  work dirs were no longer cleaned up. The unit's `HOME` is now
  `<prefix>/runners/<type>/home`. Redeploy to create these directories with
  mode 0700 for the service user before restarting listeners.
- **Declared job sizes are charged and released exactly once** (#177): a
  job cancelled while waiting for a worker slot no longer leaves its cores
  and GB committed; a job admitted before the first successful host probe
  keeps its declared size (a `ram-gb-32` job was charged as 4 GB); a
  `cpu-cores-all` default RAM no longer overflows on 32-bit builds; and the
  capacity snapshot clamps the 1 core / 4 GB default to the host, so a host
  with a RAM budget under 4 GB reports one slot instead of zero.
- **`scaleset-admin sync-labels` reads the stored labels back** (#177)
  instead of trusting the update response, and reports replacing an empty
  label list as an update.
- **Listener pulls no longer fail on hosts with docker-credential-pass**:
  `scaleset-listener@.service` sets `HOME` to the instance's runner home.
  Under `ProtectHome` the docker CLI could not reach the credential store, so
  every job whose image was not cached exited 126 within 50 ms and its GitHub
  job stayed queued.
- **Both runner images carry the baseline host tools jobs call.**
  Self-hosted jobs used to run on a full Ubuntu host, so org workflows call
  host tools outside any container. On the ephemeral GPU runner,
  omniverse_web_viewer's Tier B job passed its visual test and then failed
  with "python3 is required to verify the attestation", because
  `ghcr.io/ycpss91255-lab/gpu-runner` had no python3. Both
  `images/runner-gpu.Dockerfile` and `images/runner-cpu.Dockerfile` now
  install `ca-certificates curl git iproute2 jq python3 unzip xz-utils`
  (`--no-install-recommends`) in one block shared byte-for-byte, so both
  images provide `bash curl docker git gzip jq python3 sha256sum ss tar unzip
  xz`. The PR build and the publish job check every tool with `command -v`
  in both images before anything is pushed.
- **The GPU runner image ships the Docker CLI with Compose and Buildx.**
  GPU jobs that drive the host Docker daemon failed within seconds with
  "docker: command not found", because `ghcr.io/ycpss91255-lab/gpu-runner`
  carried only the runner and the CUDA stack.
  `images/runner-gpu.Dockerfile` now installs the static docker CLI 29.10.1
  from download.docker.com, verified by SHA-256 (client only, no daemon),
  and the same Compose v5.7.1 and Buildx v0.39.0 plugins as the CPU image.
  The plugin install is one block shared byte-for-byte with
  `images/runner-cpu.Dockerfile`, so the two images cannot drift. No docker
  group is baked in; the provisioner's `--group-add` of the socket GID grants
  access. The PR build and the publish job smoke-test all three commands in
  the GPU image. The sample GPU type no longer sets `build_tool: kaniko` and
  shows `docker_socket` as a commented, root-equivalent opt-in.
- **The orphan sweep now removes stale JIT credential env files.** A job
  killed when the listener restarted left its mode-0600
  `jit-<id>.<rand>.jitconfig.env` file in the runner work folder, because the
  sweep removed only `jit-*` directories. The sweep now also deletes these
  files for jobs that are not running, and `listener/provision-job.sh`
  removes its own env file when it is terminated mid-job.

- **Pin the sample CPU image and runner release fallback to 2.338.2.**
  The previously pinned 2.335 runner could log "Listening for Jobs" while
  jobs stayed queued because GitHub stopped dispatching to the stale runner
  with self-update disabled. The deployment guide explains how to refresh the
  CPU pin and rebuild the GPU image.

- **The scale-set listener avoids the 404 from acquiring request ID 0.**
  It acquires valid available request IDs in one batch after acknowledging the
  envelope, matching [upstream v0.4.0 `handleMessage`](https://github.com/actions/scaleset/blob/v0.4.0/listener/listener.go).
  Every poll advertises the resolved pool bound. The listener reconciles
  `TotalAssignedJobs` at startup, on messages with statistics, and on empty
  polls using the latest known statistics. Idle, busy, and dispatched runners
  count toward the capped target. Each new runner gets its JIT config just
  before dispatch, after local admission. Assignment events can supply metadata
  within the shortfall, even with a zero request ID. Duplicate raw job IDs are
  skipped while an assignment is pending dispatch or running.
  End-to-end delivery of a live job remains unverified (#134).
  Acquisition and mint requests each have a 30-second timeout by default.
  On SIGTERM the listener still acquires available jobs for the acknowledged
  envelope, skips minting for assignments still waiting for admission or a
  worker slot, drains its workers, and closes the session with a fresh bounded
  context.
- **Listener deployment fills in the scale-set owner and installed script paths.**
  The listener uses the configured owner, the hostname, or a generated UUID in
  that order. It resolves default script paths under the installation's
  `listener/` directory. Deployment reruns backfill absent or empty settings
  and replace effective relative script paths with absolute installed paths.
  They preserve absolute paths and reuse the stored token. Deployment derives
  a missing owner from `hostname` and fails if that lookup fails or is empty.
  Deployment warns to rotate a potentially exposed token before restoring an
  existing environment file to mode 0600.
- **Job provisioning writes the default history ledger under the runner home.**
  The provisioner resolves the runner home before loading the history library,
  so the default ledger is `RUNNER_HOME/history/ledger.tsv`.

- **Listener jobs no longer fail with `./run.sh: not found`.** The per-job
  container bound the fresh, empty per-job host dir over `/runner` and ran
  `./run.sh` from there, so the runner the image ships at `/home/runner` was
  never reached and every job exited 127. The host dir was also 0700 and owned
  by the service user while the container runs as uid 1001, so the job could not
  have written to it either. The container now works from the image's runner
  home (`RUNNER_CONTAINER_HOME`, default `/home/runner`) and no host directory is
  mounted into a job: `_work` and `_diag` live in the container's writable layer
  and `--rm` removes them. The JIT credential still reaches the runner only via
  the sibling `--env-file` (#136, #140, #155), and no `--privileged` or
  `label=disable` is used.

- **`require_gh_auth` no longer hangs on a host with a locked GNOME Keyring.**
  It ran `gh auth status`, which asks the Secret Service about every stored
  account; in a headless/SSH session the unlock prompt can never show, so the
  call never returned and `add-runner.sh`, `remove-runner.sh`, `set-labels.sh`,
  `init.sh` and `install-deps.sh` wedged. The check is now `gh api user`, which
  resolves only the active token, bounded by `timeout(1)` (`GH_AUTH_TIMEOUT`,
  default 15s). A timeout prints a FAIL line naming the locked keyring and the
  workarounds (unlock it, `GH_TOKEN`, or `gh auth login --insecure-storage`).

- **A `.claude` or `.agents` symlink is now ignored (#119).** A worktree gets
  the main checkout's hooks by symlinking `<worktree>/.claude` to the main
  checkout's `.claude/`, but `.gitignore` listed `.claude/` and `.agents/` with
  a trailing slash, which matches only a real directory -- so the symlink sat in
  the untracked set, one `git add -A` away from being committed. Both patterns
  are now slash-less and root-anchored (`/.claude`, `/.agents`), the same form
  as `/runners`, and the comment no longer claims the directory is unrelated to
  the repo's tooling: it holds this repo's hooks (#114) and stays untracked by
  choice.

- **The architecture overview teaches the deploy command as it is now**
  (#117): `doc/arch/overview.html` predated the `--config-url` rename and the
  `just` operator recipes, so it spelt the target flag `--org-url` and named only
  the scripts. It now writes `sudo just deploy --config-url ...` and
  `sudo just teardown`, and the zero-to-first-job section shows the
  single-repository target (`https://github.com/<owner>/<repo>`) beside the
  organisation one -- the target a personal repo needs, which the old wording
  hid. `--org-url` still works as an alias; nothing about deployment changed.

- **`just --list` describes the recipes instead of trailing off mid-sentence**:
  `just` takes only the comment line immediately above a recipe, and most
  recipes here carry a multi-line explanatory block -- so what surfaced was each
  block's last line. The discovery surface for the whole file read as thirteen
  fragments (`coverage # none at all -- the container itself is started with
  --network none.`, `pull # and \`coverage\` all run with no outbound network.`),
  which is close to no information at the one place everybody looks first.
  `install-listener` already carried the fix -- keep the block, close it with a
  bare `#`, then one summary line -- so that existing shape is now applied to
  the rest. Additive: no explanatory prose was removed, since those blocks carry
  the reasoning for the flags they describe.

- **Omitting `--type` is reported as a missing flag, not as an unreadable
  config**: the shipped sample configures two runner types, so a first run
  without `--type` is the newcomer's path, and it ended at `FAIL: could not read
  <config>` -- a message that sends the operator to debug a file which is
  perfectly fine, when the invocation was short one flag. The admin tool had
  already diagnosed it correctly on the line above; the wrapper then overwrote
  that verdict with a worse one. It now names the flag instead, and leaves the
  tool's own message to say what it found rather than restating the count.
  `--dry-run` on the shipped sample is therefore usable without already knowing
  the answer. #184 fixed this same wrong-fault shape for a *missing tool*; it
  survived for this cause because the tool exits 1 here rather than 127, which
  left the existing "name one with `--type`" line on a branch that could never
  be reached. A genuinely unreadable config still says so, and a test holds both
  arms apart.

- **`script/cleanup.sh` actually prunes again**: it had been refusing every
  single deletion while reporting success, so nothing was ever reclaimed and a
  scheduled cleanup was silently a no-op (on the machine this was found, 2.7 GB
  of stale `bin.X` / `externals.X` dirs, self-update remnants and old `_diag`
  logs had accumulated under a weekly cron that looked like it was working).
  `assert_under_runner_home` compared the two paths at different degrees of
  resolution: `cleanup.sh` canonicalizes each prune target with `readlink -f`
  first (the rm-safety hardening that stops a hostile job escaping the tree via
  a symlinked `_work`), while `RUNNER_HOME` was left exactly as derived -- and
  it ordinarily traverses a symlink, because the repo ships `src/runners`
  pointing at the sibling state dir. A resolved child can never be a lexical
  prefix match for an unresolved anchor, so the guard rejected the very paths it
  exists to permit. Both sides are now canonicalized before comparing, which
  also tightens the guard: an escaping symlink is judged on its target rather
  than its name. The `RUNNER_HOME` validation chokepoint stays lexical on
  purpose -- it must accept a directory that does not exist yet, and
  `readlink -f` fails on a missing parent.

- **`script/deploy-listener.sh` is one command from a clean checkout**: it reads
  the runner-type config through `scaleset-admin show`, so it needs that binary
  before every other step -- earlier than the local half that builds and
  installs it. It never built one and never looked in the checkout's own build
  output, so a freshly cloned repository could not run the command at all until
  someone had run `just build-admin` and put `bin/` on `PATH` by hand: exactly
  the multi-step runbook the command exists to replace. It now settles which
  binary to use first -- an explicit `SCALESET_ADMIN_BIN`, else this checkout's
  build output, else `PATH`, else `just build-admin` (the same recipe the local
  half already runs for the listener). The build output outranks `PATH` on
  purpose: the local half installs the listener built from *this* source tree,
  so the tool that reads the config has to be the one that matches it. `--dry-run`
  keeps its promise -- it may build that one binary, and says so when it does,
  but installs nothing, changes nothing on GitHub and asks for no token.

- **A missing admin tool is reported as a missing admin tool, not as an
  unreadable config**: with nothing to run, the command used to print `FAIL:
  could not read <config path>`, which points at a perfectly good file and
  sends the operator to debug the wrong thing. "The tool could not be run" and
  "the tool ran and rejected the config" are different faults with different
  fixes, and the config-reading helper could not tell them apart: it piped the
  command straight into `sed`, so the caller got *sed's* exit status and every
  failure arrived looking the same. The tool's status now survives, a missing
  tool names itself and says how to build one, and a config the tool rejected is
  reported with the tool's own diagnostic and the binary that rejected it.
  after**: it was prompted for at the environment-file step, which is in the
  LOCAL half and therefore runs *after* the GitHub half has already tried to
  create the scale set. On a host that had not already exported `GITHUB_TOKEN` --
  the first-time deploy this command exists for -- the create was handed an
  empty token and failed. It is now asked for once, up front, and serves both
  halves; it is not asked for at all when neither half needs it (a
  `--skip-github` re-run whose environment file is already in place). The test
  stub for the create now insists on the same credentials the real command
  requires, so the ordering is observable instead of assumed -- it was invisible
  before precisely because the stub accepted any environment.

- **Documentation no longer claims `SCALE_SET_NAME` is "the workflows' runs-on
  target"**: it is not. A workflow's `runs-on` is matched against the scale
  set's **labels**; the scale set name is only an identifier. The two coincide
  only when the scale set was created with its name as its single label -- which
  is the default when a runner type declares no labels of its own, and is
  exactly why the name looks like the routing target when it is not. The failure
  mode is silent: the job sits in `queued` with no error anywhere, and the REST
  job status stays `queued` even after a job has been assigned to a scale set,
  so `queued` alone is not evidence of a routing failure. This is now stated
  prominently in `deploy/README.md`, `listener/README.md`, the config schema
  description and the EnvironmentFile sample, and asserted by a test rather than
  left to trust.

- **The routing labels are written explicitly, never left to an implicit
  fallback**: the scale-set client fills a scale set's labels from its name only
  when the field arrives empty, and relying on that left the routing key
  recorded nowhere -- the implicitness behind the "job just sits in queued"
  confusion. A runner type that declares no labels now has its labels set to
  exactly the scale set name, written out, so the recorded configuration always
  states what the routing key is.

- **The listener no longer panics when its scale set does not exist**: the
  scale-set client reports "no such scale set" as `(nil, nil)`, not as an error,
  and the entrypoint dereferenced that -- so pointing a listener at a scale set
  nobody had created yet produced a nil-pointer stack trace where the operator
  needed one sentence. It now fails with an error naming the scale set and the
  command that creates it.

- **`just coverage` is reproducible offline and pins the bats it measures
  with**: the recipe used to run `apt-get update && apt-get install -y bats`
  inside the kcov container on every run, so coverage needed the Debian archive
  to be reachable (it failed outright on a restricted network with `E: Unable
  to locate package bats`) and measured whatever bats version the archive
  carried that day. `script/fetch-bats.sh` is now the single source of truth
  for the bats-core release used -- version, cache location, download URL and
  sha256, the same shape `lib/runner-release.sh` has for the actions/runner
  tarball -- and caches a verified copy on the host, which the recipe mounts
  read-only into the container. Nothing is installed at run time, the container
  is started with `--network none`, and `just pull` warms the cache alongside
  the images, so after one fetch the whole check runs with no outbound network.
  The report location and the Codecov upload are unchanged. The report is also
  now written as the invoking user rather than root, so a second `just
  coverage` no longer fails on its own leftover output.

- **`script/remove-runner.sh` is no longer destructive without a preview or a
  confirmation**: it deregisters a runner, uninstalls its systemd service, and
  `rm -rf`s its directory, but the preview/confirm contract existed only on the
  aggregate path (`script/uninstall.sh`) — running it directly destroyed a
  runner with nothing standing in the way. It now carries the same contract as
  `uninstall.sh` and `cleanup.sh`: it prints the plan (target runner, the
  deregistration, the service uninstall, the directory to be removed), prompts
  before the destructive step, and refuses a non-interactive run that did not
  pass `--yes`. New flags: `-n` / `--dry-run` (print the plan, change nothing)
  and `-y` / `--yes` (skip the prompt; required for non-TTY runs). `uninstall.sh`
  forwards `--yes` to the child, so the aggregate teardown is unchanged.

- **A runner type's `runtime:` is now actually applied**: the value was parsed
  into the typed config and then dropped -- never carried into the listener
  config or the per-job provision request, never exported across the shell-out
  boundary, and never turned into a flag -- so the shipped sample's
  `runtime: nvidia` on the GPU type promised a runtime shim that was never
  applied. It now travels `RunnerType.Runtime` -> `RUNNER_RUNTIME` ->
  `--runtime <value>` on the per-job container run; an empty value adds no flag
  and leaves the engine default in force. The value is free text (it names a
  shim registered with the local engine), so a wrong one makes the engine refuse
  the run loudly instead of being silently ignored.

- **`hardening_profile` is removed from the runner-type config**
  (**breaking**): it was pure metadata. The field was parsed, carried into the
  listener config and the provision request and exported as
  `RUNNER_HARDENING_PROFILE`, but nothing on the bash side ever read it, and the
  container seam applies exactly ONE hardening baseline to every job container --
  so `device` and `default` differed in nothing at all. A knob that promises a
  security posture and changes nothing is a silent failure, so the promise is
  withdrawn rather than faked. A config that still sets `hardening_profile` now
  fails the load naming the field (strict decoding) instead of being quietly
  accepted; remove the line. Differentiated hardening, if wanted, would be
  reintroduced through an ADR that first defines what the profiles differ in.

- **An unknown key in the runner-type config is now rejected, not silently
  ignored**: the authoritative parser (ADR-0003) decodes with YAML strict field
  checking, so a typo'd knob (`reserv:` for `reserve:`) or a field dropped by a
  schema change fails the load naming the offending field
  (`field reserv not found in type listener.Concurrency`) instead of decoding
  into nothing and leaving the real field at its zero value. Configuration
  fails closed and loudly; it never fails silently.

- **`just build-listener` no longer fails on a host-owned checkout**: the recipe
  now passes `-buildvcs=false`, so the root-in-container build over the bind
  mount is not broken by git's "dubious ownership" VCS-stamp error. CI now also
  runs the release build recipe (not just `go build ./...`), so a recipe
  regression is caught before an operator hits it at deploy time.

- **A deployed listener can now reach the engine and write its work root.**
  `script/deploy-listener.sh` created the `ci-runner` service user and stopped
  there, so on a rootful docker host the listener could not open the daemon
  socket, and `deploy/README.md` told the operator to `usermod` by hand. The
  deploy now adds the user to the `docker` group when the engine is rootful
  docker (no `podman` on `PATH`, a `docker` group present), and skips a user
  that is already a member. Separately, `deploy/scaleset-listener.service` ran
  under `ProtectSystem=strict` with its `ReadWritePaths` commented out, so
  `RUNNER_HOME` (`/opt/github-runner-listener/runners`, which holds the per-job
  work root and the history ledger) was read-only. The unit now grants that
  path, and the deploy creates it owned by the service user.

### Added

- **The operator commands are on `just` now, not only on script paths.**
  `just --list` is where anyone looks first, and it listed lint, test, coverage
  and build work exclusively -- so the three things actually needed on a runner
  host were discoverable only by already knowing which script to run. `just
  deploy`, `just teardown` and `just remove-runner` are thin passthroughs over
  the scripts that already did this work: every flag reaches them unchanged, so
  the printed plan, the confirmation prompt, `--dry-run` and `--yes` behave
  exactly as before. `sudo` is deliberately not baked in -- a `--dry-run` changes
  nothing and should not demand a password -- so it stays `sudo just deploy ...`
  when you mean it.

- **`script/check-token.sh` / `just token`: answer "is the admin token there and
  still valid" without ever printing it.** There was no way to ask. Checking
  meant opening a root-only file and pasting the secret into a command, which is
  how a credential ends up in shell history and in the host process table. It
  reports where the environment file is, its mode (flagged when it is not 0600),
  whether a token is present, absent, or still the shipped placeholder -- a
  distinct and common state, where the deploy ran, the file looks right and
  nothing works -- and what scopes GitHub says the token carries, noting when
  `admin:org` is absent, since that is what the scale-set API needs. The token
  reaches `gh` through the environment, never argv. Reading the file needs root;
  without it the mode and presence answers still hold, and it says which part it
  could not read. `--no-verify` keeps the whole thing offline.

- **A dispatch-only smoke workflow that proves a self-hosted runner can
  actually run a job.** `script/status.sh` reporting `online` only proves the
  runner *connected*; it says nothing about whether a job can be assigned,
  checked out and executed. There was no way to establish that short of waiting
  for real work to land, so standing a machine up (or relocating one) ended on
  an unverified claim. `.github/workflows/selfhosted-smoke.yaml` fills that gap:
  it identifies the host, prints the PATH the runner actually replays from its
  `.path` snapshot and names any dead entries in it, checks the repo out, proves
  the work tree is writable, and reports container-engine and GPU visibility
  without failing when either is absent. The `runs-on` labels come from a
  dispatch input, so one workflow smoke-tests any runner type.

  It is **manual only, and that is a security boundary rather than a
  preference**: `pull_request` fires for forks, so a wider trigger would let a
  stranger's push execute on the runner host, where docker-group membership is
  root-equivalent. `test/bats/unit/selfhosted_smoke_workflow.bats` holds that
  shut -- a tripwire per property (dispatch-only, actions pinned by commit sha,
  read-only token, bounded runtime), each verified by mutation to fail when its
  property is removed.

- **`doc/arch/overview.html`: a rendered architecture overview.** The repo had
  ADRs recording individual decisions and a PRD recording principles, but
  nothing that showed the shape of the system -- no topology, no module
  dependency map, and no picture of any operator flow. Sixteen numbered sections
  with inline SVG, following the convention already used in the `base` repo (one
  self-contained HTML file, light and dark palettes via CSS custom properties,
  zh-TW captions with English technical terms, an ADR cross-reference table at
  the end). Two of the sections answer questions the existing docs did not: how
  to get from a bare host to a first job, and what each way of growing the fleet
  actually costs -- including that changing a scale set's routing labels has no
  command yet, and that a second runner type on one host needs its own unit and
  environment file.

- **`script/deploy-listener.sh`: one interactive command that stands a machine
  up.** Deployment was a multi-step manual runbook -- build, install, create a
  service user, write a 0600 environment file, install a systemd unit, enable
  it, start it -- and a runbook is a thing people mean to follow. Nothing had
  ever actually been deployed. This is one command that does all of it.

  It covers **both halves and says which is which**: the GitHub side (create
  the runner type's scale set, if it is not already there) and the local side
  (build, install under the prefix, service user, environment file, systemd
  unit, enable, start). The outward action is announced in full -- the scale
  set, its routing labels, the runner group -- and confirmed before anything is
  created. An existing scale set is reported as a skip; on the second and later
  machines nothing outward is needed at all, and `--skip-github` says so up
  front.

  **Idempotent and re-runnable**: an existing service user, an environment file
  already in place at 0600, an already-current unit and an already-enabled unit
  are each detected and skipped rather than failing. An already-running unit is
  **restarted** rather than left alone, so a re-run after a config change takes
  effect instead of reporting success over a stale process.

  **The token is prompted for and is not a flag** -- there is no `--token`, and
  the parser has no case for one. `/proc/<pid>/cmdline` is world-readable, so a
  token in an argument is a token any local user can read, and it would sit in
  shell history besides. It goes straight into a root-only file that is
  *created* at 0600 before anything is written to it, using only shell
  redirection and the `printf` builtin, so it never becomes an argument to an
  exec'd process and is never echoed to the terminal.

  **It verifies rather than assumes.** `systemctl is-active` alone is not
  evidence: a listener that cannot find its scale set exits, is restarted by
  `Restart=always`, and sits there looking healthy while nothing works. The run
  requires journal evidence that the listener *connected* and is reporting
  capacity, and fails the deploy otherwise. It ends by printing the literal
  `runs-on:` line -- and a whole workflow -- for the first job, with the
  reminder that the job's REST status stays `queued` even after it has been
  assigned to the scale set, so the journal is what to watch.

  `--dry-run` previews both halves and changes nothing; `--yes` is required for
  a non-interactive run, the same contract the destructive scripts carry.

- **`script/teardown-listener.sh`: the matching reversal.** Stops and disables
  the unit and removes the unit file, the environment file (which holds the
  token) and the install prefix, with the same preview/confirm contract. It
  deliberately does **not** delete the scale set, and has no flag that does:
  the scale set is shared by every machine serving the runner type, so
  decommissioning one host must not stop serving the rest. Retiring the type is
  a separate explicit act (`scaleset-admin delete`). The prefix is validated
  lexically before it is used as an `rm -rf` target.

- **`scaleset-admin show`**: reports what the config says about a runner type
  as `key=value` lines (`name`, `scale_set`, `labels`, `image`, `runs_on`), and
  makes no network call. It is how the deploy command learns a type's scale set
  and routing labels without a second YAML parser written in shell -- ADR-0003
  keeps the Go loader the only parser, and a shell copy would drift on exactly
  the field that decides whether any job ever runs. The labels reported are the
  effective ones, so a type declaring none reports the scale set name it will
  actually route on rather than an empty field.

- **`scaleset-admin`: a command that creates and deletes a runner scale set**
  (`just build-admin`, installed by `just install-listener`). The repo could
  connect to a scale set but had nothing that made one, so an operator following
  the deploy runbook reached "fill in the scale set name" with no way to obtain
  a scale set at all -- the step that made the whole ephemeral path
  undeployable. `scaleset-admin create` / `scaleset-admin delete` close that.

  It is driven by `deploy/runner-types.yaml`, not by ad-hoc flags: the scale set
  NAME comes from the type's `scale_set` and the routing LABELS from its
  `labels`, and neither can be passed on the command line. That keeps the config
  the single source of truth for routing, so the config and the live scale set
  cannot be made to disagree by a one-off invocation.

  `create` is **idempotent**: a second run over an existing scale set changes
  nothing, reports the existing id and exits 0, so standing up another machine
  against the same runner type needs no GitHub-side step. If the live labels
  have drifted from the config it says so rather than quietly reusing a scale
  set nobody's config describes. `delete` is a separate, explicit, `--yes`-gated
  verb that nothing else in the repo invokes, and deleting an absent scale set
  is a successful no-op. Both accept `--dry-run`, and both announce exactly what
  they will do on GitHub before doing it. `GITHUB_CONFIG_URL` / `GITHUB_TOKEN`
  are read from the environment and deliberately are not flags -- a token in a
  flag is a token in the host process table.

- **Both commands print the literal `runs-on:` line to paste into a workflow.**
  Given that targeting the wrong thing is this system's most expensive mistake,
  printing the exact answer is worth more than explaining it.

- **Coverage floors are enforced, and coverage now blocks a merge**
  (`script/coverage-gate.sh`, `just coverage-gate` / `just coverage-go`):
  coverage used to be a metric that could not fail anything -- the CI job
  carried `continue-on-error: true`, ran only on pushes to `main`, and was
  deliberately left out of the `ci-rollup` `needs:` list, on the stated grounds
  that the measurement was not reproducible. It is reproducible now, so it holds
  a line. Two floors, each pinned on one line in the gate script: bash line
  coverage from the kcov cobertura report, and the Go total from `go tool cover
  -func` for the `listener` package. `listener/cmd/scaleset-listener` is
  excluded from the Go measurement -- it reads environment variables and wires
  the pieces together, and is covered at the integration and system level, per
  the layered coverage strategy in `doc/PRD.md` §0.4. The gate fails closed: a
  missing or unparseable report exits non-zero rather than passing on nothing.
  The `coverage` CI job now runs on every push and PR and has joined the
  `ci-rollup` `needs:` list, which means PRs pay for kcov instrumentation; that
  is what a gate costs. The Codecov upload is unchanged and still runs even when
  a floor is missed.

- **ADR structure lint** (`script/lint-adr.sh`, `just lint-adr`): the structural
  lint `doc/PRD.md` §0.5 requires. Every record in `doc/adr/` is machine-checked
  instead of relying on review discipline: the `NNNN-kebab-case-title.md`
  filename pattern (`README.md` exempt) and numbering uniqueness, the four
  required sections (`## Context`, `## Decision`, `## Alternatives`,
  `## Consequences`) exactly once at column 0, a `Status` inside the permitted
  set (`Proposed` / `Accepted` / `Amended (YYYY-MM-DD, #NNN)` /
  `Superseded by ADR-NNNN` / `Rejected`) whose `Superseded by` target exists,
  and the one-line `> Serves: Invariant N — <invariant title>` back-pointer
  (or `> Serves: mechanism, no corresponding invariant`) whose invariant title
  is matched against the §0.2 headings in `doc/PRD.md`, so a renamed invariant
  cannot drift out of the ADRs unnoticed. It runs on the `just lint` path and as
  the `adr-lint` CI job inside the `ci-rollup` gate, so a drifting ADR blocks the
  merge. The five existing ADRs are migrated in the same change (back-pointers
  added, `## Considered options` renamed to `## Alternatives`, the three
  free-text `Status` spellings normalised); numbering is unchanged.
- **`doc/PRD.md` — the principles layer (PRD §0)**: a single document stating
  what must hold for every feature in this repo, and how to decide when goals
  pull against each other. It records the 8 product invariants (never fail
  silently; defaults fall towards safety; one source of truth; a strict test
  bar; extension is configuration; one container per job; documentation
  self-contained and derived from code; one producing function per named
  concept), the 7 design principles N-1..N-7, each with an explicit
  `Serves: Invariant N` back-pointer, the replaceable implementation specs that
  sit beneath the test bar, the ADR format spec (numbering, required sections,
  permitted `Status` values, amend vs supersede), and the priority order used to
  settle conflicts. Every rule is written out in full, so no other document is
  needed to follow it.

- **Reactive live-admission for runner concurrency** (ADR-0005, #163): the
  listener now admits each job against a live host reading (`host-probe.sh`),
  keeping a per-resource reserve headroom free (default 10%, the only knob and
  upward-only), so the concurrent-runner count is derived from live capacity
  rather than a fixed number. **Breaking:** the `concurrency: { mode: fixed,
  count: N }` block and the `MAX_RUNNERS` operator env are removed; an empty
  `concurrency` block is now reactive, and a GPU type opts into device-count
  sizing with `mode: auto` (reactive GPU/VRAM is the #164 follow-up). (#163, epic #165)

- **`--runner-home <path>` CLI option**: every runner-managing script now
  accepts the runner-home path as a flag, not only the `RUNNER_HOME` env var.
  Precedence is option > env > default. Resolved and validated once at the
  single SEC-3 chokepoint in `lib/common.sh` (a bad path from the flag is
  refused exactly like a bad env value), so a stale exported `RUNNER_HOME` no
  longer silently points a script at the wrong place. (#76)

- **Ephemeral / just-in-time (JIT) runner mode** (ADR-0001/0002/0003, PRD #132):
  a Go scale-set listener (official `actions/scaleset`, built in-container so the
  host needs no Go) provisions one fresh single-use container per job, minting
  the JIT config via the client's `GenerateJitRunnerConfig`. Per-runner-type YAML
  config (one scale set per type: labels, image, devices, runtime, build tool,
  auto-sized concurrency), starting with GPU. Bounded worker
  pool auto-sized from host device count; container + temp-dir reaper; a systemd
  unit supervises the listener as a non-privileged user. (#84-#90, #92, #94)
- **Job history / audit trail** (ADR-0002): every job's metadata is recorded to
  an append-only, secret-redacted ledger plus a full log / `_diag` archive,
  captured before teardown under `RUNNER_HOME/history`; `history.sh` queries by
  id / time / repo / outcome; retention bounded by size (GB) + age (days). (#93)

### Changed

- **Three rules that were enforced only by local hooks are now merge gates.**
  A hook runs on one machine: a push from anywhere else was never checked, so
  each of these rules was in practice half enforced -- and a rule whose failure
  produces no signal has the same effect as no rule at all. Each is now a lint
  script with an executable spec, on the `lint` path and in the `ci-rollup`
  `needs:` list, the same way the ADR structure lint is:
  - `just lint-changelog` (CI `changelog-lint`) fails a branch that changes
    something an operator can observe without adding a `doc/changelog/
    CHANGELOG.md` entry. Documentation, tests and repo metadata never warrant
    one. It judges the branch against its merge base with `BASE` (default
    `origin/main`), and fails closed when that ref cannot be resolved.
  - `just lint-readme-sync` (CI `readme-sync-lint`) fails when `README.md` and
    the three translations drift apart structurally -- a section added to,
    removed from, or demoted in one language, or a code example present in one
    only. Heading text is not compared, because it is translated.
  - `just lint-doc-citations` (CI `doc-citation-lint`) fails a `file.ext:NN`
    citation or a hardcoded count of something the tree enumerates, in the
    project's own markdown. Fenced code blocks and URLs are not checked, and a
    genuine exception carries an inline `<!-- doc-lint-allow -->` marker.
- **The bash test suite is layered by level.** Every `.bats` file used to sit
  flat in `test/smoke/`, but the contents had long since outgrown the name:
  some cases source one library and call one function, others assemble a whole
  container argv out of several libraries, or drive an operator-facing script
  end to end. A red check on that directory said only "something in bash
  broke". The suite now lives under `test/bats/`, split into `unit` (one
  function or one file in isolation) and `integration` (several scripts or
  libraries working together), with the levels defined in `doc/test-levels.md`.
  `just test` still runs the whole suite and is unchanged as the default check;
  `just test-unit` and `just test-integration` run one level each, and the CI
  bats job runs them as two steps so the log names the level that broke. No
  test's behaviour or assertions changed — this is a move plus path plumbing.
  `system` and `acceptance` are deliberately **not** created yet; the document
  records what each waits for.
- `add-runner.sh` now defaults to the ephemeral / scale-set path; the legacy
  persistent `config.sh`-once + `svc.sh` systemd runner is kept behind an
  explicit `--persistent` opt-in. (#84)
- CI / tooling entry ported from `make` to a root `justfile`, mirroring the
  base repo (which migrated its self-test entry to `just`). `just lint` /
  `test` / `check` / `coverage` / `pull` (+ `lint-host` / `test-host`) replace
  the `Makefile.ci` targets verbatim, and the listener build/install
  (`just build-listener` / `install-listener`) replaces the top-level
  `Makefile`; image pins stay overridable and the kcov `seccomp=unconfined`
  ptrace flags carry over unchanged. Both makefiles are removed. (#78)

### Security

- Adversarial hardening of the ephemeral-runner path (red-team campaign,
  #136–#155). The single-use JIT credential is delivered only via a mode-0600
  env-file (`ACTIONS_RUNNER_INPUT_JITCONFIG`) and never appears on any host or
  in-container argv / `/proc/<pid>/cmdline` (#136, #155). An attacker-controlled
  `JobID` can no longer break out of the credential-shred trap into host command
  execution (#142) nor steer `cleanup.sh`'s `rm -rf` outside `RUNNER_HOME`
  (#144); the orphan reaper reaps by container **ID** with a refcounted
  tracked-set, so a forged / newline-bearing label can neither remove arbitrary
  host containers nor untrack a live job (#137, #138, #147, #148). The durable
  job-history store no longer ingests attacker-controlled streams at all: raw job
  stdout/stderr is not persisted (its authoritative copy is GitHub's job console
  log), `_diag` is not captured from the job-writable mount, the store holds only
  the trusted, secret-redacted ledger (`0700`), and the external push hook ships
  only trusted metadata — ending a secret-redaction-bypass cascade at the root
  instead of chasing per-encoding scrubbers (#140, #141, #143, #145, #146,
  #149–#154). See ADR-0002 / ADR-0003.
- Per-job containers are hardened by default: `--cap-drop=ALL`,
  `--security-opt no-new-privileges`, seccomp + MAC kept enforced (no
  `label=disable`; `:Z` relabel), `--pids-limit`, and the Docker socket is
  **not** mounted into jobs by default. Device access is least-privilege via
  precise `--device` passthrough (no `--privileged`); image builds are daemonless
  (Kaniko / BuildKit). The single-use JIT credential crosses the Go→bash boundary
  as a mode-0600 file, never on argv. (#89, #90, #133)
- `add-runner.sh` now verifies the org's fork-PR approval gate before enabling
  public-repo dispatch. Registering an org runner flips
  `allows_public_repositories=true` (lowering GitHub's 2024+ safe default); the
  complementary protection is the org's "Require approval for all outside
  collaborators" gate. add-runner now reads that gate
  (`fork-pr-contributor-approval`) and **refuses to register** unless it is
  `all_external_contributors`, so the tool can no longer leave one knob lowered
  without the other. `--force` opts out (accepting the fork-PR exposure).
  `status.sh` gains an `APPROVAL-GATE` column next to `PUBLIC-DISPATCH` so a
  one-sided configuration is visible and cannot drift silently. `lib/common.sh`
  gains `github_fork_pr_approval_policy` / `fork_pr_gate_is_safe`. (#48)
- CI supply-chain hardening: third-party GitHub Actions are now pinned to a
  commit SHA (with a trailing version comment) instead of a floating major tag
  (`actions/checkout`, `codecov/codecov-action`), and the workflow declares a
  least-privilege top-level `permissions: contents: read`. (#57)
- The downloaded actions/runner tarball is now verified against the SHA-256
  GitHub publishes for the release asset before extraction (`init.sh` strict,
  `update.sh` best-effort on the offline/no-gh path; a mismatch always aborts).
  A supply-chain check at the download point. `lib/common.sh` gains
  `verify_sha256` / `runner_asset_digest` / `verify_runner_tarball`.
- Documented the runner-user privilege model in the README security section
  (all locales): the runner user is in the `docker` group (≈ root), an accepted
  trade-off for a single-tenant self-managed host whose real boundary is the
  dispatch approval gate; rootless Docker/Podman is the noted upgrade path for
  untrusted/multi-tenant use.

### Documentation

- `doc/PRD.md` now cites code by **name instead of by line number**, and records
  no derived counts. Every `file:line` reference was replaced with the function,
  constant, `justfile` recipe, CI job or test name it points at, so an edit
  elsewhere in a file can no longer silently invalidate a citation; the
  hardcoded test-suite figures (numbers of `.bats` files, `@test` cases,
  `_test.go` files and `func Test`) were dropped in favour of the commands that
  print them. Same reasoning as invariant 3: a number or a line copied into a
  document is a second copy with no drift check. The factual claims were
  re-verified against the tree at the same time — the runner-type config loader
  now rejects an unknown key (so that is recorded as an upheld example, not a
  gap), `script/remove-runner.sh` now has its preview and confirmation gate,
  `hardening_profile` is gone and `runtime` is wired end to end, and the ADR
  structure lint is listed among the checks the gate actually runs.
- README self-containment (#83): removed the ADR-0011 / ADR-0012 (and the
  stray ADR-0001) citations from all four READMEs -- the Security model now
  explains the two GitHub knobs (outside-collaborator approval gate +
  `allows_public_repositories`) purely inline, and the References section drops
  the external `ycpss91255-research/isaac` ADR links, keeping only the GitHub
  docs. An executable spec (`test/bats/unit/readme_no_adr_refs.bats`) guards the
  no-`ADR-00xx` rule going forward.
- README accuracy + locale sync (#70): the `status.sh` sample output now shows
  the `APPROVAL-GATE` column, the Security model documents that `add-runner.sh
  org` verifies the approval gate before enabling public-repo dispatch (and the
  `--force` override), and the quick-start path lists the approval-gate
  prerequisite. The zh-TW / zh-CN / ja READMEs were brought up to parity with
  the English one (APPROVAL-GATE, `--force`, and links to SECURITY.md and the
  troubleshooting runbook, which they were missing).
- README onboarding (#71): added an `Uninstall` section (TOC + walkthrough for
  `remove-runner.sh` and `uninstall.sh`, including what teardown does not touch)
  and a TL;DR reminder to set a non-`gpu` label on non-GPU hosts, across all
  four locales.
- Added `SECURITY.md` with a private vulnerability-reporting channel (GitHub
  private advisories) and a threat-model summary (single-tenant + root-
  equivalent posture, the two org safety knobs, supply-chain scope, and what is
  out of scope). Linked from the README security model. (#54)
- README onboarding (all locales): the TL;DR and Quick start now use
  `<your-org>` / `<other-org>` placeholders instead of the author's real org as
  copy-paste command arguments, with an inline note that `<your-org>` is your
  own GitHub organization (and how to use a repo-scoped runner for a personal
  account). Prerequisites now list "a GitHub org you have admin/owner rights
  on" as an explicit access requirement. (#53)
- Added a troubleshooting runbook (`doc/runbook/TROUBLESHOOTING.md`, linked from
  the README) mapping each `status.sh` state (`offline` / `not-found` / `n/a` /
  `stopped` / `public-BLOCKED`) plus queued-job, disk-full, `gh`-auth-expiry and
  host-rebuild label-drift situations to a cause, a first diagnostic command,
  and a fix. (#56)
- README (all locales): documented `status.sh`'s `--watch` / `--interval` /
  `--no-color` flags; expanded the English `init.sh` / `update.sh` rows to
  describe runner-version resolution (the translations already had it);
  corrected the public-repo security note to GitHub's actual setting name
  ("Require approval for all outside collaborators"); and switched the
  quick-start to `git clone ... && cd github_runner` so it no longer collides
  with the deprecated `~/github_runner` runner-state path.

### Fixed

- `add-runner.sh` no longer fails the whole run when enabling org public-repo
  dispatch fails: the runner is already registered and online by that point, so
  the idempotent flag PATCH is now a warning (with retry guidance) instead of a
  fatal error that falsely signalled the registration had failed. (#51)
- `cleanup.sh` no longer deletes a runner's in-use `bin.X` / `externals.X` when
  the `bin` symlink is missing (e.g. a half-extracted runner): an empty active
  version now skips variant pruning for that runner instead of marking every
  version dir stale. The safe `_work/_update` remnant pruning still runs. (#50)
- `update.sh` now verifies a cached tarball before extraction, not only on
  download: a cache hit no longer skips the integrity check (best-effort on the
  offline/no-gh path, but a mismatch still aborts + rm's the file). H1.
- `update.sh` now upgrades each runner independently: a single runner's
  stop/extract/start failure is reported and no longer aborts the whole loop
  (which previously left earlier runners stopped and later runners untouched).
  The run ends with an `N updated, M failed` summary and a non-zero exit when
  any runner failed, mirroring `cleanup.sh` / `uninstall.sh`. (#49)
- `set-labels.sh` now pre-gates on `gh` auth like the other mutating scripts
  (`add-runner.sh` / `remove-runner.sh`), failing with one clear line instead
  of a raw mid-operation API error. M1.
- `add-runner.sh`'s re-run guard now detects a registered-but-serviceless
  runner (a prior run whose `svc.sh install` never landed) and reinstalls the
  service instead of falsely reporting "already configured".
- `add-runner.sh` / `remove-runner.sh` now print their full `usage()` on a bad
  scope argument; `resolve_target`'s usage strings no longer emit a literal
  "...".
- `schedule-cleanup.sh --install` no longer leaves a stray leading blank line
  in a previously-empty crontab (B3).
- `add-runner.sh` removes the partial target directory if extraction /
  registration fails before `.runner` is written, so a retry starts clean
  instead of re-extracting over a half-populated tree (B1).
- Documented the idempotency nuances of `update.sh` (the agent self-updates,
  the second run is a no-op, the extract is GNU-tar-only) and `set-labels.sh`
  (always a live API call, not a local no-op) in their headers (B2 / B5).

### Changed

- The shared library was reorganized into focused modules, each behind its own
  seam: `lib/runner-layout.sh` (on-disk layout — dir / agent name / `_org`
  marker / `.runner` / systemd unit / active version), `lib/runner-service.sh`
  (the `svc.sh` lifecycle + `runner_service_running`), `lib/runner-release.sh`
  (the release tarball — `resolve_runner_version`, the cache name / path / URL,
  `find_cached_tarball`, and the SEC-5 `verify_*` trio), and
  `lib/runner-config.sh` (the `config.sh` register / deregister). Functions
  other entries below describe as living in `lib/common.sh` (the `verify_*`
  trio, `resolve_runner_version`, `find_cached_tarball`, the layout helpers,
  `runner_service_running`) now live in those modules. Every entry script also
  guards its `main "$@"` so it can be `source`d for unit tests, and every
  GitHub call funnels through the single `_gh` seam. Behaviour is unchanged —
  this is internal structure + testability (`CONTEXT.md` documents the modules).
- README + zh-TW / zh-CN / ja docs corrected for `update.sh` semantics (it
  seeds the binary then lets each runner self-update on its next job, it does
  not "replace" the binaries in place) and for GPU verification being skipped
  on non-GPU hosts; the translations expanded the `init.sh` / `update.sh`
  version-fallback conditions to match the English rows.
- `schedule-cleanup.sh` gained `--dry-run` (`-n`): print the merged crontab
  `--install` / `--uninstall` would write without touching the live crontab.
- `status.sh --watch` no longer emits cursor-home / clear-screen escapes under
  `--no-color` / `NO_COLOR` / a non-TTY, so piped or captured output stays
  clean (the raw escapes are gated the same way SGR colors are).
- `install-deps.sh` now documents its apt-style (default-yes) prompts.
- `script/init.sh`: the NVIDIA GPU is now **optional** (#34). It auto-detects a
  GPU via `nvidia-smi` — present → the docker `--gpus` runtime check still runs;
  absent → both GPU checks are skipped and init proceeds as a non-GPU host,
  reminding you that the default `gpu` label should be changed
  (`configure.sh --labels …`). The runner binary was already GPU-agnostic; only
  init's gates assumed a GPU. README Requirements updated (all locales).
- UX alignment across scripts: `status.sh`'s interval short flag is now `-i`
  (was `-n`), removing the cross-script collision where `-n` means `--dry-run`
  in `cleanup.sh` / `uninstall.sh`; `status.sh` also honors the `NO_COLOR`
  convention. The mutating scripts (`add-runner.sh`, `remove-runner.sh`,
  `set-labels.sh`) now pre-check `gh` auth and fail with one clear line instead
  of a raw mid-operation error; `remove-runner.sh` fetches the remove-token
  before any service teardown so an auth/network failure can't strand a
  half-deregistered runner. `uninstall.sh` per-item markers are plain words
  (was unicode ✓/✗) to avoid mojibake in non-UTF-8 viewers.
- `init.sh`, `add-runner.sh`, `remove-runner.sh`, `update.sh` now accept
  `-h`/`--help` (intercepted before argument dispatch, so `init.sh --help` no
  longer tries to register a runner for an org literally named "--help").
- Runner labels are now configurable instead of hard-coded to `gpu`.
  `add-runner.sh` reads `LABELS` from an optional `${RUNNER_HOME}/setup.conf`
  (default `gpu`, so existing flows are unchanged) generated by the new
  `script/configure.sh`.
- CI gates merges through a single `ci-rollup` aggregator check (mirroring
  `base`'s self-test.yaml), required by branch protection on `main` together
  with `shellcheck` + `bats`. CI runs on GitHub-hosted `ubuntu-latest` so
  `github_runner` stays validatable without a working self-hosted runner
  (ADR-0012 — avoids the bootstrap chicken-and-egg; the runner-provisioning
  tool must not depend on the runners it provisions).

- All entry-point scripts (`init.sh`, `add-runner.sh`, `remove-runner.sh`,
  `status.sh`, `update.sh`, `uninstall.sh`) moved from the repo root into
  `script/`. Invocation paths change to `./script/<name>.sh ...`;
  `RUNNER_HOME` resolution and shared `lib/common.sh` are unchanged. CI,
  Makefile.ci, all 4 README locales and bats tests follow.

### Added

- `cleanup.sh --work-caches` (#58): opt-in pruning of entries under each runner's
  reused `_work/_tool` / `_work/_actions` download caches older than
  `RUNNER_WORK_CACHE_KEEP_DAYS` (default 7). Only runs for an **idle** runner —
  one with no `Runner.Worker` process under its `bin/` — and treats a missing
  `pgrep` as busy (fail-safe), so it never prunes a cache a live job is using.
  The default / scheduled run still never touches `_work`; `_work/<repo>` build
  trees are intentionally left to the operator.
- `status.sh` health-check support: `--check` (`-c`) prints the table once then
  exits non-zero if any runner is unhealthy (not `online`, or its local service
  is not running), suitable for cron / monitoring; `--json` emits a
  machine-readable array (one object per runner) for piping into Prometheus
  textfile / Nagios-style checks. Notification is intentionally left to the
  caller's alerting (the exit code / JSON are the integration points). (#52)
- `cleanup.sh` disk hygiene (#55): rotates `_diag/*.log` older than
  `RUNNER_DIAG_KEEP_DAYS` (default 14, recent logs kept) and reports
  `RUNNER_HOME` filesystem usage, warning at/above `RUNNER_DISK_WARN_PCT`
  (default 90) that it does not reclaim `_work/<job-id>` job dirs (tracked in
  #58). New `lib/common.sh` helper `disk_usage_percent`.
- Substantial smoke-test coverage: the `status.sh` rendering pipeline, the
  `remove-runner.sh` rm-guard helper, `init.sh`'s `cache_tarball`, `update.sh`'s
  no-op + verify-fail paths, `uninstall.sh`'s cache-only run + failure summary,
  the `install-deps.sh` guards, and `lib/common.sh` helper edge cases.
- `script/install-deps.sh`: install the CLI prerequisites (`gh`, `jq`, `curl`,
  `sudo`) on an apt/Ubuntu host and drive `gh auth login --scopes admin:org`.
  `-y` accepts every install prompt, `--dry-run` reports what's missing without
  installing. Docker + the NVIDIA Container Toolkit are assumed already present.
  Idempotent. README Prerequisites gains install guidance + access/network
  requirements (all locales).
- `script/configure.sh`: generate / update `${RUNNER_HOME}/setup.conf`.
  `--labels <csv>` sets the labels for newly registered runners; no args
  prints the current effective config. `lib/common.sh` gains `load_config`,
  `validate_labels`, and `runner_agent_id` helpers (unit-tested in
  `common.bats`).
- `script/set-labels.sh`: relabel an already-registered runner live via the
  GitHub API (`PUT .../actions/runners/{id}/labels`) — no remove + re-register.
  Usage `org <org> <csv>` / `repo <owner> <repo> <csv>`.
- `script/status.sh` now shows each runner's current labels in a `LABELS`
  column.

- `lib/common.sh`: `list_runners` enumerates every configured runner under
  `${RUNNER_HOME}` as a TAB-separated stream
  (`scope · org · name · runner_dir · scope_id`, scope_id optional). Walk
  semantics (skip `.bin/`, require `.runner`, silent on missing
  `RUNNER_HOME`) match what every existing caller already did inline.
  `script/status.sh`, `script/uninstall.sh`, `script/cleanup.sh`, and
  `script/update.sh` now consume the helper instead of re-implementing
  the walk. Layout knowledge concentrates in `lib/common.sh`. Bats
  coverage: 7 new cases in `common.bats`, suite goes from 54 to 61.

- `script/schedule-cleanup.sh`: install / inspect / remove a user-crontab
  entry that runs `cleanup.sh` on a schedule (daily / weekly / monthly,
  time and day-of-week selectable). Interactive prompts by default; same
  flags also accepted non-interactively (`--every`, `--at`, `--day`,
  `--status`, `--uninstall`). Cron command wraps `cleanup.sh --yes` in
  `flock -n ${RUNNER_HOME}/.cleanup.lock` so overlapping fires exit
  silently, and appends output to `${RUNNER_HOME}/.cleanup.log`. A
  marker comment (`# github_runner cleanup`) tags the entry so install
  / uninstall stay idempotent without touching unrelated crontab lines.
- `script/cleanup.sh`: prune stale artifacts left behind by GitHub's
  auto-update cycle -- old `bin.X` / `externals.X` version dirs (each
  pair ~600 MB), older cached tarballs under `${RUNNER_HOME}/.bin/`
  (keeps the highest-version), and `_work/_update*` remnants. Mirrors
  `uninstall.sh` UX: `--dry-run` previews, `--yes` skips the prompt
  (required non-TTY). Never touches `.runner` / `.credentials*` / logs /
  in-flight job dirs, so safe to schedule.
- `lib/common.sh`: `resolve_runner_version()` queries GitHub for the
  latest released actions/runner tag at install time, falling back to a
  pinned safe version (bumped from `2.319.1` to `2.334.0`) when offline
  / `gh` missing / API rate-limited. `RUNNER_VERSION=...` env override
  still wins. Refs #10.
- `lib/common.sh`: `find_cached_tarball()` returns the highest-version
  tarball in `${RUNNER_HOME}/.bin/`, so `add-runner.sh` extracts the
  freshest cached release rather than a version pinned at source.
  Refs #10.
- Bats tests for both new helpers (env override, gh-missing fallback,
  empty cache, multi-version cache picks the highest).
- `uninstall.sh`: counterpart to `init.sh`. Enumerates every runner
  registered through this checkout, calls `remove-runner.sh` per target,
  and clears the cached tarball under `${RUNNER_HOME}/.bin/`. Prompts by
  default; `--yes` skips for non-interactive runs, `--dry-run` previews
  without touching state. Deliberately does NOT alter org runner-group
  flags (see Security model + #6) or remove the github_runner checkout
  itself. Closes #11.
- `.gitignore`: `/runners` (no trailing slash) so a symlink at
  `<repo_root>/runners` -- used when the user splits the parent dir into
  `src/` (this checkout) and a sibling `../runners/` install -- stays
  ignored. The directory case is still covered.
- Apache-2.0 `LICENSE`.
- `doc/changelog/CHANGELOG.md` initialized.
- `make coverage` target (`Makefile.ci`) running bats under kcov
  instrumentation inside `kcov/kcov` image. Refs #1.
- CI `coverage` job uploading kcov XML to Codecov on push-to-main only.
  Codecov badge added to all four README variants. Refs #1.
- `lib/common.sh`: `enable_public_repos_dispatch(org)` helper flips the
  Default runner group's `allows_public_repositories=true`. Required so
  workflows in public repos can dispatch to org-level self-hosted runners
  (GitHub's 2024+ default is `false`, which silently strands public-repo
  jobs in queued state). Refs #6.
- `add-runner.sh`: after registering an `org`-scoped runner, calls
  `enable_public_repos_dispatch` so the configuration is one-step rather
  than a follow-up workaround. Refs #6.
- `status.sh`: new `PUBLIC-DISPATCH` column shows the runner group flag
  per org (`public-ok` / `public-BLOCKED` / `n/a`) so configuration drift
  is visible at a glance. Refs #6.
- README + 4-language variants document the two-knob security model
  (outside-collaborator approval gate + `allows_public_repositories`)
  and why flipping the latter on is safe when the former is set. Refs #6.

### Changed

- `init.sh`, `add-runner.sh`, `update.sh` now use the dynamic helpers
  above; `RUNNER_TARBALL` constant in `lib/common.sh` removed (was
  version-pinned and stale every release). Behaviour unchanged when
  `RUNNER_VERSION` is set; otherwise these scripts now pick up the
  latest release automatically instead of starting on `2.319.1` and
  immediately self-updating on first connect. Refs #10.
- `Makefile` targets now run `shellcheck` / `bats` inside the
  `ghcr.io/ycpss91255-docker/test-tools:latest` image (aligns with
  `ycpss91255-docker/base`). `lint-host` / `test-host` retained for
  host-side runs that do not require docker.
- CI workflow (`.github/workflows/ci.yaml`) updated to use the same
  test-tools image so local and CI runs share the exact tool versions.
- `actions/checkout` bumped from `@v4` to `@v6` in `ci.yaml` to align
  with `ycpss91255-docker/base`. Refs #1.
- `Makefile` renamed to `Makefile.ci` (no top-level `Makefile`), aligning
  with `ycpss91255-docker/base` convention. All `make` invocations now
  require `-f Makefile.ci`. Refs #1.

### Changed (BREAKING for existing installs)

- Default `RUNNER_HOME` moved from `${HOME}/github_runner` to
  `<repo_root>/runners/` (alongside the repo checkout). Single clone now
  owns all runner state; no separate `~/github_runner` directory needed.
  Override via `RUNNER_HOME=...` env var before invoking any script.
  `.gitignore` covers `/runners/` and `/coverage/`.

  **Migration for existing runners installed at `~/github_runner/`**:
  before pulling this change, deregister with the old `RUNNER_HOME`
  pointing at the old location:

  ```bash
  RUNNER_HOME=~/github_runner ./remove-runner.sh org ycpss91255-docker
  RUNNER_HOME=~/github_runner ./remove-runner.sh org ycpss91255-research
  ```

  Then pull, and re-register with the new default location:

  ```bash
  ./init.sh ycpss91255-docker
  ./add-runner.sh org ycpss91255-research
  ```

## [0.1.0] - 2026-05-28

### Added

- Initial release: 5 shell scripts (`init.sh`, `add-runner.sh`,
  `remove-runner.sh`, `status.sh`, `update.sh`) plus `lib/common.sh` shared
  helpers for provisioning self-hosted GitHub Actions runners on a GPU host.
- `init.sh <org>` chains the first runner registration.
- `add-runner.sh` accepts `org <org>` or `repo <owner> <repo>`.
- `~/github_runner/<org>/_org/` layout, two-layer to leave room for future
  per-repo runner directories under `<org>/<repo>/`.
- Smoke-level `bats` tests covering argument parsing, idempotency, and
  prereq failure paths for all five scripts.
- CI: shellcheck + bats on hosted ubuntu-latest runner.

Implements [ADR-0012] in the consuming workspace repo.

[ADR-0012]: https://github.com/ycpss91255-lab/isaac/blob/main/doc/adr/0012-research-org-split-dual-org-runners.md
[Unreleased]: https://github.com/ycpss91255-lab/github_runner/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/ycpss91255-lab/github_runner/releases/tag/v0.1.0
