#!/usr/bin/env bash
# provision-job.sh -- the listener's per-job container entrypoint (ADR-0001
# Phase 4). The Go scale-set listener (cmd/scaleset-listener) shells out to
# THIS script for every ASSIGNED job; it is the thin bridge from the Go loop to
# the Phase 3 container provisioner seam (lib/runner-container.sh's
# runner_container_run), so that seam stays the single source of truth for the
# fresh, single-use, rootless-container isolation.
#
#   provision-job.sh <job-id> <jit-config-file> <image>
#
# The single-use JIT config crosses the Go->bash boundary as a FILE, never on
# argv (ADR-0003 / #133): the encoded runner credential would otherwise be
# visible in the host process table (ps / /proc) for the whole job. This script
# reads the file's content; the Go listener writes it mode 0600 in a per-job
# temp dir and removes it at teardown, so only the path appears on argv.
#
# The widened shell-out contract (ADR-0003; #117/#119) carries the per-type
# fields as EXPLICIT environment (kept off the process table), read by the
# container seam in lib/runner-container.sh:
#   RUNNER_DEVICES            space-separated host device nodes -> precise
#                             --device passthrough (never --privileged, #117)
#   RUNNER_RUNTIME            container runtime / hardware shim (e.g. nvidia)
#                             -> one --runtime <value>; empty = engine default
#   RUNNER_BUILD_TOOL         daemonless image builder (kaniko/buildkit), #119
#   RUNNER_DOCKER_SOCKET      opt-in host Docker socket path (empty = off), #116
#   RUNNER_JOB_WORKDIR       absolute same-path work folder for socket jobs
#   RUNNER_GPU                index of the GPU a vram job is pinned to (#180);
#                             empty = not pinned
#   RUNNER_VRAM_GB            VRAM GiB charged, or "unknown" for an unpinned
#                             vram-mode job
#   RUNNER_VRAM_TOTAL_GB      whole GiB of the pinned card (#185); empty when
#                             not pinned. Both reach the job container as env of
#                             the same names, by case:
#                               pinned job: RUNNER_VRAM_GB=<GiB> and
#                                 RUNNER_VRAM_TOTAL_GB=<GiB>
#                               unpinned fallback: RUNNER_VRAM_GB=unknown, no
#                                 RUNNER_VRAM_TOTAL_GB
#                               ordinary job: neither
#
# Each invocation runs EXACTLY ONE ephemeral job in a throwaway container that
# is torn down on exit (--rm), then returns the in-container job's exit status
# so the listener can surface a failed job. The per-job dir is removed on exit,
# and the image's bundled run.sh consumes the JIT config minted server-side.
set -euo pipefail

# Locate lib/ relative to this script (the listener dir lives beside the repo
# root's lib/), so the container seam is sourced the same way the shell scripts
# under script/ source common.sh.
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
# shellcheck source=SCRIPTDIR/../lib/runner-container.sh
source "${SCRIPT_DIR}/../lib/runner-container.sh"

usage() { echo "usage: provision-job.sh <job-id> <jit-config-file> <image>" >&2; }

[[ $# -eq 3 ]] || { usage; exit 2; }
job_id=$1
jit_file=$2
image=$3
# The JIT config arrives as a FILE PATH, never on argv (ADR-0003 / #133). Read
# its content here so the encoded credential stays off the host process table.
[[ -f "${jit_file}" ]] || { echo "FAIL: JIT config file not found for job ${job_id}: ${jit_file}" >&2; exit 2; }
encoded=$(cat -- "${jit_file}")
[[ -n "${encoded}" ]] || { echo "FAIL: empty JIT config for job ${job_id}" >&2; exit 2; }

# A throwaway per-job runner dir, mounted only for socket jobs. It holds no
# persistent state -- the JIT config makes the runner single-use -- and is
# removed on exit so nothing from this job can poison the next. The dir name
# carries the job id for traceability.
#
# The per-job work root DEFAULTS under RUNNER_HOME (#130), so the runner dir --
# and therefore the rm -rf teardown target below -- sits within the SEC-3 rm
# chokepoint rooted at RUNNER_HOME, beside the rest of the runner state, rather
# than scattered under /tmp. RUNNER_HOME is resolved the same way common.sh does
# (repo_root/runners) when unset, so the direct-source path (this script does
# not source common.sh) still anchors under the same tree. RUNNER_WORK_ROOT
# overrides it for tests / alternate layouts.
#
# runner_work_root is shared with reap.sh (#148). RUNNER_HOME is also needed
# by the history store (lib/runner-history.sh), which anchors under it.
: "${RUNNER_HOME:=$(cd -- "${SCRIPT_DIR}/.." && pwd -P)/runners}"
# Job-history store (ADR-0002): the capture-before-teardown hook lives here, so
# forensics are captured out-of-band BEFORE the container/temp dir is removed.
# shellcheck source=SCRIPTDIR/../lib/runner-history.sh
source "${SCRIPT_DIR}/../lib/runner-history.sh"
work_root="$(runner_work_root)"
if [[ -n "${RUNNER_DOCKER_SOCKET}" ]]; then
  runner_dir=${RUNNER_JOB_WORKDIR:-}
  if [[ "${runner_dir}" != /* || "${runner_dir}" == */ ||
        "${runner_dir}/" == *//* || "${runner_dir}/" == */../* ||
        "${runner_dir}/" == */./* || "${runner_dir}" == *[:[:space:][:cntrl:]]* ||
        "$(dirname -- "${runner_dir}")" != "${work_root}" ||
        "${runner_dir##*/}" != "jit-${job_id}."* ]]; then
    printf 'FAIL: invalid RUNNER_JOB_WORKDIR for job %q\n' "${job_id}" >&2
    exit 2
  fi
  # A socket workdir is world-writable. Keep its parent private on fresh hosts.
  ( umask 077; mkdir -p -- "${work_root}"; )
  if ! mkdir -- "${runner_dir}"; then
    printf 'FAIL: could not create RUNNER_JOB_WORKDIR %q\n' "${runner_dir}" >&2
    exit 2
  fi
else
  mkdir -p -- "${work_root}"
  runner_dir="$(mktemp -d "${work_root%/}/jit-${job_id}.XXXXXX")"
fi

# No state from this job survives to poison the next: the per-job runner dir is
# removed on exit. There is NO separate captured job log -- the container's
# combined stdout/stderr is FULLY attacker-controlled job-console output whose
# authoritative copy already lives in GitHub's job log, so we never durably
# capture that stream on the host (ADR-0002 / #154).
# The container seam writes the JIT credential to a mode-0600 sibling env file
# (<runner_dir>.jitconfig.env) and removes it with a RETURN trap. That trap does
# not run when this script is terminated mid-job (e.g. SIGTERM on a listener
# restart), so the EXIT trap removes the env file too.
# Peak VRAM sampler state (#180): a pinned job's peak is kept in a private
# sibling of the runner dir (never inside it: a socket job's runner dir is
# mounted into the job), removed with the rest on exit.
vram_peak_file=""
vram_sampler_pid=""
vram_sampler_stop() {
  if [[ -n "${vram_sampler_pid}" ]]; then
    kill "${vram_sampler_pid}" 2>/dev/null || :
    wait "${vram_sampler_pid}" 2>/dev/null || :
    vram_sampler_pid=""
  fi
}
# shellcheck disable=SC2317  # called by the EXIT trap
cleanup() {
  vram_sampler_stop
  if [[ -n "${vram_peak_file}" ]]; then
    rm -f -- "${vram_peak_file}" || :
  fi
  rm -f -- "${runner_dir%/}.jitconfig.env"
  runner_workdir_purge "${runner_dir}" "${image}"
}
trap cleanup EXIT
if [[ -n "${RUNNER_GPU}" ]]; then
  vram_peak_file=$(mktemp "${runner_dir%/}.vram.XXXXXX" 2>/dev/null) || vram_peak_file=""
fi
if [[ -n "${RUNNER_DOCKER_SOCKET}" ]]; then
  chmod 0777 -- "${runner_dir}"
fi

# Hand the single-use JIT config + image + job id to the Phase 3 seam; it runs
# `<cli> run --rm ...` so the container is single-use and torn down on exit,
# executing run.sh --jitconfig <encoded> inside it. The job id gives the
# container a deterministic name + managed-by/job-id labels (#104) so the reaper
# can correlate it. The bounded variant arms a watchdog that stops+removes the
# container if it outlives RUNNER_JOB_MAX_LIFETIME (#107).
#
# The exit status is captured (not propagated immediately) so the
# capture-before-teardown hook (#123) can run on EVERY job -- success and
# failure -- AFTER the job exits but BEFORE the EXIT trap removes the container's
# runner dir. `|| status=$?` keeps `set -e` from aborting before capture.
#
# The container's combined stdout/stderr is sent to /dev/null, NOT forwarded to
# provision-job's own stdout. That stdout is the listener's durable journald sink
# (the Go provisioner sets cmd.Stdout = os.Stdout and the listener runs as a
# systemd unit), so forwarding the raw, attacker-controlled stream there is what
# let a hostile `echo "$JITCONFIG"` survive in journald (#151). Not forwarding it
# at all is the root-cause fix (#154): the job console lives in GitHub; the
# listener still gets the job's outcome via the exit status below and its own
# structured per-job record (#131). provision-job's OWN diagnostics (FAIL lines)
# remain on its stderr, unaffected by this redirect of the container run.
#
# A job pinned to a GPU (#180) has that GPU's used VRAM sampled while it runs
# (once before, every RUNNER_VRAM_SAMPLE_INTERVAL seconds, once after) and the
# peak recorded in its ledger record, so repos can choose vram-gb-<N> from data.
# The peak is for the WHOLE GPU, not this job alone: nvidia-smi's per-process
# view misses Vulkan/graphics contexts (Isaac/Kit), and container PIDs would
# need mapping (ADR-0007). Best-effort: a failing nvidia-smi records no peak
# and never fails the job.
vram_sample() {
  local used prev=""
  used=$(timeout -k 1s 2s nvidia-smi --query-gpu=memory.used --format=csv,noheader,nounits \
    -i "${RUNNER_GPU}" 2>/dev/null) || return 0
  used=${used//[[:space:]]/}
  [[ ${used} =~ ^[0-9]{1,9}$ ]] || return 0
  prev=$(cat -- "${vram_peak_file}" 2>/dev/null) || return 0
  if [[ -z "${prev}" ]] || (( 10#${used} > 10#${prev} )); then
    { printf '%d\n' "$((10#${used}))" >"${vram_peak_file}"; } 2>/dev/null || :
  fi
  return 0
}
if [[ -n "${vram_peak_file}" ]]; then
  vram_sample
  # The TERM trap kills the pending sleep too, so stopping the sampler leaves
  # no orphaned sleep behind.
  sampler_parent=$BASHPID
  (
    sleep_pid=""
    trap '[[ -z "${sleep_pid}" ]] || kill "${sleep_pid}" 2>/dev/null; exit 0' TERM
    while kill -0 "${sampler_parent}" 2>/dev/null; do
      sleep "${RUNNER_VRAM_SAMPLE_INTERVAL:-5}" &
      sleep_pid=$!
      wait "${sleep_pid}" || break
      sleep_pid=""
      if kill -0 "${sampler_parent}" 2>/dev/null; then
        vram_sample
      fi
    done
    if ! kill -0 "${sampler_parent}" 2>/dev/null; then
      rm -f -- "${vram_peak_file}"
    fi
  ) </dev/null >/dev/null 2>&1 &
  vram_sampler_pid=$!
fi
status=0
runner_container_run_bounded "${runner_dir}" "${encoded}" "${image}" "${job_id}" \
  >/dev/null 2>&1 || status=$?

gpu_fields=()
if [[ -n "${RUNNER_GPU}" ]]; then
  peak=""
  if [[ -n "${vram_peak_file}" ]]; then
    vram_sampler_stop
    vram_sample
    peak=$(cat -- "${vram_peak_file}" 2>/dev/null) || peak=""
  fi
  gpu_fields=(
    "gpu_index=${RUNNER_GPU}"
    "vram_charged_gb=${RUNNER_VRAM_GB:-}"
    "gpu_used_peak_mib=${peak}"
    "vram_peak_scope=whole_gpu"
  )
elif [[ "${RUNNER_VRAM_GB:-}" == unknown ]]; then
  gpu_fields=("gpu_used_peak_mib=" "vram_peak_scope=unavailable")
fi

# Capture-before-teardown hook (ADR-0002, #123/#154): write ONLY the trusted
# ledger record (#124, secrets redacted; mirrored per-job) and run the
# external-push seam (#128) -- BEST-EFFORT, so a capture failure is logged and
# never blocks the teardown below. No attacker-controlled job stdout/_diag is
# durably persisted. The per-type forensic context the listener knows (image
# digest, host, runner type, devices, trigger, scale set/labels) arrives as
# EXPLICIT environment (ADR-0003), forwarded as trusted ledger fields; unset ones
# are simply absent.
runner_history_capture "${job_id}" "${status}" \
  "image=${image}" \
  "image_digest=${RUNNER_IMAGE_DIGEST:-}" \
  "host=$(hostname 2>/dev/null || echo unknown)" \
  "runner_type=${RUNNER_TYPE:-}" \
  "scale_set=${RUNNER_SCALE_SET:-}" \
  "labels=${RUNNER_LABELS:-}" \
  "devices=${RUNNER_DEVICES:-}" \
  "trigger_repo=${RUNNER_TRIGGER_REPO:-}" \
  "trigger_workflow=${RUNNER_TRIGGER_WORKFLOW:-}" \
  "trigger_commit=${RUNNER_TRIGGER_COMMIT:-}" \
  "trigger_actor=${RUNNER_TRIGGER_ACTOR:-}" \
  "${gpu_fields[@]}"

# Propagate the in-container job's exit status so the listener can surface a
# failed job and tear its session down. The EXIT trap now removes the runner dir
# (after capture has copied what it needs into the durable history store).
exit "${status}"
