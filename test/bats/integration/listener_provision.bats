#!/usr/bin/env bats
# Smoke tests for listener/provision-job.sh -- the scale-set listener's per-job
# container entrypoint (ADR-0001 Phase 4). The Go scale-set listener
# (cmd/scaleset-listener) shells out to this script for every ASSIGNED job; the
# script is the thin bridge from the Go loop to the Phase 3 container seam
# (lib/runner-container.sh's runner_container_run). These tests stub the
# container CLI (docker) on a clean PATH and capture its argv, asserting the
# script runs ONE single-use container (--rm) with the JIT config passed
# through -- NO real image pulled, NO real container run. Mirrors the
# runner_container.bats PATH-stub + argv-capture style; the listener's Go
# provisioning loop is unit-tested separately under listener/ (go test).

setup() {
  ROOT="${BATS_TEST_DIRNAME}/../../.."
  SCRIPT="${ROOT}/listener/provision-job.sh"

  WORK=$(mktemp -d)
  # Provisioned per-job runner dirs land here, not in the real RUNNER_HOME.
  export RUNNER_WORK_ROOT="${WORK}/work"
  mkdir -p "${RUNNER_WORK_ROOT}"

  # The job-history store (ADR-0002) lands in a throwaway dir, never the real
  # RUNNER_HOME, so the capture-before-teardown hook (#123) is exercised here.
  export RUNNER_HISTORY_DIR="${WORK}/history"
  export RUNNER_HISTORY_LEDGER="${RUNNER_HISTORY_DIR}/ledger.tsv"

  # The JIT config crosses the boundary as a FILE, never on argv (#133). The Go
  # listener writes it; here a helper drops the encoded value in a 0600 file and
  # echoes its path, so each test passes a PATH where the old contract passed the
  # encoded value directly.
  jit_file() {
    local f
    f=$(mktemp "${WORK}/jit.XXXXXX")
    chmod 600 "${f}"
    printf '%s' "$1" > "${f}"
    printf '%s' "${f}"
  }

  STUB=$(mktemp -d)
  CAP="${WORK}/cli.args"
  MODE_CAP="${WORK}/workdir.mode"
  unset RUNNER_DOCKER_SOCKET RUNNER_JOB_WORKDIR
  # A docker stub records the cli name + full argv (one token per line so --rm /
  # the image / the passed-through run command can be grepped exactly), then
  # exits CLI_RC (default 0) so teardown / failure propagation can be asserted.
  cat >"${STUB}/docker" <<EOF
#!/usr/bin/env bash
echo "name=docker" >> "${CAP}"
printf '%s\n' "\$@" >> "${CAP}"
for arg in "\$@"; do
  if [[ -n "\${RUNNER_JOB_WORKDIR:-}" &&
        "\$arg" == "\${RUNNER_JOB_WORKDIR}:\${RUNNER_JOB_WORKDIR}:Z" ]]; then
    stat -c %a -- "\${RUNNER_JOB_WORKDIR}" > "${MODE_CAP}"
    touch -- "\${RUNNER_JOB_WORKDIR}/job-output"
  fi
done
# Emit a recognisable line on stdout so the captured job log (#125) is non-empty.
echo "JOB-CONTAINER-OUTPUT"
exit \${CLI_RC:-0}
EOF
  chmod +x "${STUB}/docker"
  ln -s docker "${STUB}/podman"
  # Clean PATH: only our stub plus system bins, so the seam's container-CLI
  # detection sees exactly the stub (no host docker/podman leaking in).
  PATH="${STUB}:/bin:/usr/bin"
}

teardown() { rm -rf "${WORK}" "${STUB}"; }

@test "provision-job.sh exists and is executable" {
  [ -x "${SCRIPT}" ]
}

@test "provision-job.sh reads the JIT config from a FILE and never puts it on argv (#133/#136/#155)" {
  # The encoded config arrives as a file PATH; the script reads the file and
  # hands the value to the container seam -- but the encoded value must NOT
  # appear anywhere on the HOST container CLI argv (the process table). The
  # credential reaches the container off-argv via --env-file (#136), and run.sh
  # consumes it from its ENVIRONMENT, never from any argv (#155).
  jf=$(jit_file 'ENCODEDxJITxCONFIGx==')
  run "${SCRIPT}" job-abc "${jf}" ghcr.io/acme/runner:latest
  [ "${status}" -eq 0 ]
  grep -qxF -- '--rm' "${CAP}"
  # run.sh must NOT receive --jitconfig (nor a $JITCONFIG expansion) on its argv:
  # the in-container run.sh is a HOST-visible process and /proc/<pid>/cmdline is
  # world-readable, so the credential rides the env-file only (#155).
  ! grep -qF -- '--jitconfig' "${CAP}"
  ! grep -qF -- 'JITCONFIG' "${CAP}"
  grep -qxF -- 'ghcr.io/acme/runner:latest' "${CAP}"
  # The single-use credential must NOT be on the host podman/docker argv (#136).
  ! grep -qF -- 'ENCODEDxJITxCONFIGx==' "${CAP}"
  grep -qxF -- '--env-file' "${CAP}"
}

@test "provision-job.sh rejects a JIT config passed inline (no encoded value on argv, #133)" {
  # An encoded-looking value that is NOT a readable file path must be rejected,
  # proving the script no longer accepts the JIT config directly on argv.
  run "${SCRIPT}" job-abc ENCODEDxJITxCONFIGx== img
  [ "${status}" -ne 0 ]
  [ ! -f "${CAP}" ]
}

@test "provision-job.sh issues a container 'run' (it provisions, not exec)" {
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-abc "${jf}" img
  [ "${status}" -eq 0 ]
  grep -qxF -- 'run' "${CAP}"
}

@test "provision-job.sh names + labels the container by job id (#104)" {
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-abc "${jf}" img
  [ "${status}" -eq 0 ]
  grep -qxF -- '--name' "${CAP}"
  grep -qxF -- 'gha-jit-job-abc' "${CAP}"
  grep -qxF -- '--label' "${CAP}"
  grep -qxF -- 'managed-by=github-runner-listener' "${CAP}"
  grep -qxF -- 'job-id=job-abc' "${CAP}"
}

@test "provision-job.sh passes the listener's RUNNER_DEVICES through as --device (#117)" {
  # The widened shell-out contract: the listener sets RUNNER_DEVICES in the
  # provisioner's environment; the entrypoint must carry it into the container
  # seam so each declared node lands as a precise --device (no --privileged).
  jf=$(jit_file ENC)
  RUNNER_DEVICES=$'/dev/nvidia0\n/dev/nvidiactl' run "${SCRIPT}" job-gpu "${jf}" img
  [ "${status}" -eq 0 ]
  grep -qxF -- '--device' "${CAP}"
  grep -qxF -- '/dev/nvidia0' "${CAP}"
  grep -qxF -- '/dev/nvidiactl' "${CAP}"
  [ "$(grep -cxF -- '--device' "${CAP}")" -eq 2 ]
  ! grep -qxF -- '--privileged' "${CAP}"
}

@test "provision-job.sh passes NO --device when the type declares none (#117)" {
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-cpu "${jf}" img
  [ "${status}" -eq 0 ]
  ! grep -qxF -- '--device' "${CAP}"
}

@test "provision-job.sh propagates the container's exit status (the job's result)" {
  export CLI_RC=7
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-abc "${jf}" img
  [ "${status}" -eq 7 ]
}

@test "provision-job.sh rejects an empty JIT config file" {
  jf=$(jit_file "")
  run "${SCRIPT}" job-abc "${jf}" img
  [ "${status}" -ne 0 ]
  # Never reached the container CLI for an empty config.
  [ ! -f "${CAP}" ]
}

@test "provision-job.sh rejects a missing JIT config file" {
  run "${SCRIPT}" job-abc "${WORK}/does-not-exist" img
  [ "${status}" -ne 0 ]
  [ ! -f "${CAP}" ]
}

@test "provision-job.sh requires exactly three args" {
  run "${SCRIPT}" only-one
  [ "${status}" -ne 0 ]
}

# --- per-job work root defaults under RUNNER_HOME (SEC-3 chokepoint, #130) ---

@test "provision-job.sh runs the job from the image's runner home, with no host dir mounted over it" {
  # The per-job runner dir is a fresh, empty mktemp dir (0700, owned by the
  # service user). Binding it over the container's working directory hid the
  # image's bundled run.sh and every job died with `./run.sh: not found`.
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-wd "${jf}" ghcr.io/acme/runner:latest
  [ "${status}" -eq 0 ]
  wd=$(grep -A1 -xF -- '-w' "${CAP}" | tail -n1)
  [ "${wd}" = "/home/runner" ]
  [ "$(grep -A1 -xF -- '-c' "${CAP}" | tail -n1)" = "./run.sh" ]
  ! grep -qE -- "^${RUNNER_WORK_ROOT}/jit-job-wd\.[^/]*:" "${CAP}" || false
  ! grep -qxF -- '-v' "${CAP}" || false
}

@test "provision-job.sh defaults the per-job work root under RUNNER_HOME, not /tmp (#130)" {
  # With RUNNER_WORK_ROOT unset, the per-job runner dir must be created under
  # RUNNER_HOME/work (the SEC-3 rm-root chokepoint) rather than scattered in
  # /tmp. The per-job dir is not mounted into the container; its path reaches the
  # stub's argv through the credential env-file, a sibling named
  # <runner_dir>.jitconfig.env, so we can still prove where the dir lived.
  unset RUNNER_WORK_ROOT
  export RUNNER_HOME="${WORK}/home"
  mkdir -p "${RUNNER_HOME}"
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-home "${jf}" img
  [ "${status}" -eq 0 ]
  # The env-file sibling (--env-file <runner_dir>.jitconfig.env) was under
  # RUNNER_HOME/work, so the runner dir itself was too.
  grep -qE "^${RUNNER_HOME}/work/jit-job-home\." "${CAP}"
}

@test "provision-job.sh per-job work root stays within the SEC-3 chokepoint (#130)" {
  # The per-job runner dir -- and therefore the rm -rf teardown target -- must
  # be lexically anchored under RUNNER_HOME/work, never outside it.
  unset RUNNER_WORK_ROOT
  export RUNNER_HOME="${WORK}/home"
  mkdir -p "${RUNNER_HOME}"
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-choke "${jf}" img
  [ "${status}" -eq 0 ]
  # No per-job path on the argv (the env-file sibling) escaped the chokepoint.
  ! grep -qE '^/tmp/jit-job-choke\.' "${CAP}"
  grep -qE "^${RUNNER_HOME}/" "${CAP}"
}

@test "provision-job.sh removes the per-job runner dir after the job (no residue)" {
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-abc "${jf}" img
  [ "${status}" -eq 0 ]
  # The throwaway jit-<job> dir must not survive the run.
  run bash -c "ls -d '${RUNNER_WORK_ROOT}'/jit-job-abc.* 2>/dev/null | wc -l"
  [ "${output}" = "0" ]
}

@test "provision-job.sh removes the JIT credential env file when the job succeeds or fails" {
  for rc in 0 7; do
    export CLI_RC=${rc}
    run "${SCRIPT}" job-abc "$(jit_file ENC)" img
    [ "${status}" -eq "${rc}" ]
    run bash -c "ls '${RUNNER_WORK_ROOT}'/*.jitconfig.env 2>/dev/null | wc -l"
    [ "${output}" = "0" ]
  done
}

@test "provision-job.sh removes the JIT credential and VRAM sample files when terminated mid-job" {
  # A listener restart sends SIGTERM while the container is still running. The
  # RETURN trap inside the container seam never fires on that path, so the
  # script's own EXIT trap must remove the 0600 credential env file.
  export RUNNER_JOB_MAX_LIFETIME=0
  STARTED="${WORK}/started"
  cat >"${STUB}/docker" <<EOF
#!/usr/bin/env bash
ls "${RUNNER_WORK_ROOT}"/*.jitconfig.env > "${STARTED}.env" 2>/dev/null
echo \$\$ > "${STARTED}"
exec sleep 30
EOF
  chmod +x "${STUB}/docker"
  make_nvidia_smi 0
  RUNNER_GPU=0 RUNNER_VRAM_GB=4 "${SCRIPT}" job-term "$(jit_file ENC)" img >/dev/null 2>&1 &
  pid=$!
  for _ in $(seq 1 100); do [ -s "${STARTED}" ] && break; sleep 0.1; done
  [ -s "${STARTED}" ]
  [ -s "${STARTED}.env" ]   # the env file existed while the job ran
  grep -qx 0 "${RUNNER_WORK_ROOT}"/jit-job-term.*.vram.*
  kill -TERM "${pid}"
  wait "${pid}" || :
  kill "$(cat "${STARTED}")" 2>/dev/null || :
  [ -z "$(find "${RUNNER_WORK_ROOT}" -name '*.vram.*' -print)" ]
  run bash -c "ls '${RUNNER_WORK_ROOT}'/*.jitconfig.env 2>/dev/null | wc -l"
  [ "${output}" = "0" ]
}

# --- capture-before-teardown (ADR-0002, #123/#124/#125) -------------------

@test "provision-job.sh captures a ledger record BEFORE teardown, on success (#123/#124)" {
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-hist "${jf}" ghcr.io/acme/runner:1.2
  [ "${status}" -eq 0 ]
  # A ledger line was written for this job, with its exit status and image --
  # the capture ran (and, since the runner dir is gone below, it ran BEFORE the
  # teardown that removed it).
  [ -f "${RUNNER_HISTORY_LEDGER}" ]
  grep -q 'job_id=job-hist' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'exit_status=0' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'image=ghcr.io/acme/runner:1.2' "${RUNNER_HISTORY_LEDGER}"
  # Teardown still happened: no per-job runner dir residue.
  run bash -c "ls -d '${RUNNER_WORK_ROOT}'/jit-job-hist.* 2>/dev/null | wc -l"
  [ "${output}" = "0" ]
}

@test "provision-job.sh captures a ledger record on FAILURE too (#123)" {
  export CLI_RC=7
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-bad "${jf}" img
  [ "${status}" -eq 7 ]
  grep -q 'job_id=job-bad' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'exit_status=7' "${RUNNER_HISTORY_LEDGER}"
}

@test "provision-job.sh does NOT durably persist the container's raw stdout/stderr (#154)" {
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-log "${jf}" img
  [ "${status}" -eq 0 ]
  # The container's combined stdout/stderr is FULLY attacker-controlled and its
  # authoritative copy already lives in GitHub's job console log. The durable
  # store must NOT keep a raw copy -- that whole stream is the root of the
  # #140-#153 scrub cascade. Only the trusted per-job metadata record is kept.
  [ -z "$(find "${RUNNER_HISTORY_DIR}" -name job.log)" ]
  ! grep -rq 'JOB-CONTAINER-OUTPUT' "${RUNNER_HISTORY_DIR}"
  [ -f "${RUNNER_HISTORY_DIR}/jobs/job-log/record.tsv" ]
}

@test "provision-job.sh never re-opens a job-controlled path, so a /runner symlink-swap cannot exfiltrate host files (#145/#154)" {
  # A hostile job that could write into a bind-mounted per-job dir could
  # `ln -sf /etc/shadow <dir>/job.log`. The per-job dir is no longer mounted at
  # all, so the stub below plants the symlink by hand into any per-job path it
  # is shown. The OLD design re-opened a captured log
  # BY PATH after the container exited, dereferencing such a symlink in the HOST
  # namespace. The root-cause fix captures NO job log at all -- provision-job
  # never re-opens any path the job could influence -- so the swap is inert.
  secret="${WORK}/host-secret"
  printf 'TOPSECRETHOSTFILE\n' > "${secret}"
  cat >"${STUB}/docker" <<EOF
#!/usr/bin/env bash
echo "name=docker" >> "${CAP}"
printf '%s\n' "\$@" >> "${CAP}"
for a in "\$@"; do
  case "\$a" in
    *.jitconfig.env) d="\${a%.jitconfig.env}"; mkdir -p "\${d}"; ln -sf "${secret}" "\${d}/job.log" ;;
  esac
done
echo "JOB-CONTAINER-OUTPUT"
exit \${CLI_RC:-0}
EOF
  chmod +x "${STUB}/docker"
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-swap "${jf}" img
  prov_out="${output}"
  [ "${status}" -eq 0 ]
  # The host file the symlink pointed at reaches neither provision-job's stdout
  # (the listener's journald sink) nor the durable store.
  [[ "${prov_out}" != *TOPSECRETHOSTFILE* ]]
  ! grep -rq 'TOPSECRETHOSTFILE' "${RUNNER_HISTORY_DIR}"
  [ -z "$(find "${RUNNER_HISTORY_DIR}" -name job.log)" ]
}

@test "provision-job.sh does not forward the raw container stream (incl. a printed JIT credential) to its journald stdout (#151/#154)" {
  # A hostile job step prints the single-use JIT credential to stdout (`echo
  # "$JITCONFIG"`). The OLD design cat'd the captured container log to
  # provision-job's OWN stdout, which the Go provisioner mirrors to the
  # listener's systemd journal (a durable, never-torn-down host sink), and tried
  # to SCRUB it on the way (#151) -- a bypass-prone arms race. The root-cause fix
  # does not forward the attacker-controlled stream to that durable sink at all,
  # so there is nothing to scrub and nothing to leak.
  secret='ENCODEDxJITxCREDENTIALxSURVIVESxJOURNALD=='
  cat >"${STUB}/docker" <<EOF
#!/usr/bin/env bash
echo "name=docker" >> "${CAP}"
printf '%s\n' "\$@" >> "${CAP}"
# Hostile step prints the single-use JIT credential straight to stdout.
echo "${secret}"
echo "JOB-CONTAINER-OUTPUT"
exit \${CLI_RC:-0}
EOF
  chmod +x "${STUB}/docker"
  jf=$(jit_file "${secret}")
  run "${SCRIPT}" job-jitcred "${jf}" img
  [ "${status}" -eq 0 ]
  # Neither the credential nor the benign container line reaches provision-job's
  # own stdout (journald). Asserted with [[ ]] so a violation aborts (a bare
  # `! grep` is exempt from set -e mid-body).
  [[ "${output}" != *"${secret}"* ]]
  [[ "${output}" != *JOB-CONTAINER-OUTPUT* ]]
  # And nothing of it is durably persisted in the history store either.
  ! grep -rq "${secret}" "${RUNNER_HISTORY_DIR}"
  [ -z "$(find "${RUNNER_HISTORY_DIR}" -name job.log)" ]
}

@test "provision-job.sh never writes the JIT config into the history store (#124 redaction)" {
  jf=$(jit_file 'ENCODEDxJITxSECRETx==')
  run "${SCRIPT}" job-red "${jf}" img
  [ "${status}" -eq 0 ]
  ! grep -rqi 'ENCODEDxJITxSECRET' "${RUNNER_HISTORY_DIR}"
}

@test "provision-job.sh forwards the listener's forensic env as ledger fields (#124)" {
  jf=$(jit_file ENC)
  RUNNER_TYPE=gpu RUNNER_TRIGGER_REPO=octo/repo RUNNER_TRIGGER_ACTOR=octocat \
    RUNNER_IMAGE_DIGEST=sha256:beef \
    run "${SCRIPT}" job-env "${jf}" img
  [ "${status}" -eq 0 ]
  grep -q 'runner_type=gpu' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'trigger_repo=octo/repo' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'trigger_actor=octocat' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'image_digest=sha256:beef' "${RUNNER_HISTORY_LEDGER}"
}

@test "provision-job.sh capture failure does not block teardown or the job result (#123)" {
  # An unwritable history store makes capture fail; the job's exit status must
  # still propagate and the runner dir must still be torn down.
  export RUNNER_HISTORY_DIR=/proc/nonexistent/history
  export RUNNER_HISTORY_LEDGER=/proc/nonexistent/history/ledger.tsv
  jf=$(jit_file ENC)
  run "${SCRIPT}" job-bestffort "${jf}" img
  [ "${status}" -eq 0 ]
  run bash -c "ls -d '${RUNNER_WORK_ROOT}'/jit-job-bestffort.* 2>/dev/null | wc -l"
  [ "${output}" = "0" ]
}

@test "provision-job.sh writes the default ledger under RUNNER_HOME" {
  # Exercise the installed layout with RUNNER_HOME absent from the environment.
  local prefix="${WORK}/install" jf
  mkdir -p "${prefix}/listener"
  cp "${SCRIPT}" "${prefix}/listener/"
  cp -R "${ROOT}/lib" "${prefix}/lib"
  unset RUNNER_HOME RUNNER_HISTORY_DIR RUNNER_HISTORY_LEDGER

  # Keep a broken default from writing to the host root even when run as root.
  if [[ -e /history || -L /history ]]; then
    skip "requires /history to be absent to isolate the broken default"
  fi
  cat >"${STUB}/mkdir" <<'STUB'
#!/usr/bin/env bash
for arg; do
  case "${arg}" in /history|/history/*) exit 1 ;; esac
done
exec /bin/mkdir "$@"
STUB
  chmod +x "${STUB}/mkdir"

  jf=$(jit_file ENC)
  run "${prefix}/listener/provision-job.sh" job-default-history "${jf}" img
  [ "${status}" -eq 0 ]
  grep -qxF run "${CAP}"
  grep -qF $'\tjob_id=job-default-history\t' "${prefix}/runners/history/ledger.tsv"
}


socket_job() {
  export RUNNER_DOCKER_SOCKET="${WORK}/docker.sock"
  export RUNNER_JOB_WORKDIR="${RUNNER_WORK_ROOT}/jit-job-abc.0123abcd"
  touch "${RUNNER_DOCKER_SOCKET}"
}

assert_socket_job() {
  export CLI_RC="$1"
  socket_job
  run "${SCRIPT}" job-abc "$(jit_file ENC)" img
  [ "${status}" -eq "${CLI_RC}" ]
  grep -A1 -xF -- '-v' "${CAP}" | grep -qxF -- "${RUNNER_JOB_WORKDIR}:${RUNNER_JOB_WORKDIR}:Z"
  [ "$(cat "${MODE_CAP}")" = 777 ]
  [ ! -e "${RUNNER_JOB_WORKDIR}" ]
}

@test "provision-job.sh creates, mounts and cleans up the socket workdir after success" {
  assert_socket_job 0
}

@test "provision-job.sh creates, mounts and cleans up the socket workdir after job failure" {
  assert_socket_job 7
}

assert_invalid_workdir() {
  export RUNNER_JOB_WORKDIR="$1"
  run "${SCRIPT}" job-abc "$(jit_file ENC)" img
  [ "${status}" -eq 2 ]
  [[ "${output}" == *FAIL* ]]
  [ ! -e "${CAP}" ]
}

@test "provision-job.sh rejects a missing socket workdir" {
  socket_job
  assert_invalid_workdir ''
}

@test "provision-job.sh rejects a relative socket workdir" {
  socket_job
  assert_invalid_workdir 'work/jit-job-abc.0123abcd'
}

@test "provision-job.sh rejects a socket workdir outside the work root" {
  socket_job
  assert_invalid_workdir "${WORK}/jit-job-abc.0123abcd"
}

@test "provision-job.sh rejects a socket workdir containing a parent component" {
  socket_job
  assert_invalid_workdir "${RUNNER_WORK_ROOT}/../work/jit-job-abc.0123abcd"
}

@test "provision-job.sh rejects a socket workdir containing doubled slashes" {
  socket_job
  assert_invalid_workdir "${RUNNER_WORK_ROOT}//jit-job-abc.0123abcd"
}

@test "provision-job.sh rejects a socket workdir ending in a slash" {
  socket_job
  assert_invalid_workdir "${RUNNER_JOB_WORKDIR}/"
}

@test "provision-job.sh rejects a socket workdir for another job id" {
  socket_job
  assert_invalid_workdir "${RUNNER_WORK_ROOT}/jit-job-other.0123abcd"
}

@test "provision-job.sh rejects an existing socket workdir" {
  socket_job
  mkdir "${RUNNER_JOB_WORKDIR}"
  touch "${RUNNER_JOB_WORKDIR}/keep"
  assert_invalid_workdir "${RUNNER_JOB_WORKDIR}"
  [ -f "${RUNNER_JOB_WORKDIR}/keep" ]
}

@test "provision-job.sh rejects a socket workdir symlink" {
  socket_job
  mkdir "${WORK}/target"
  ln -s "${WORK}/target" "${RUNNER_JOB_WORKDIR}"
  assert_invalid_workdir "${RUNNER_JOB_WORKDIR}"
  [ -L "${RUNNER_JOB_WORKDIR}" ]
  [ -d "${WORK}/target" ]
}

@test "provision-job.sh rejects a colon in the socket workdir" {
  socket_job
  assert_invalid_workdir "${RUNNER_JOB_WORKDIR}:bad"
}

@test "provision-job.sh rejects whitespace in the socket workdir" {
  socket_job
  assert_invalid_workdir "${RUNNER_JOB_WORKDIR} bad"
}

@test "provision-job.sh rejects a control character in the socket workdir" {
  socket_job
  assert_invalid_workdir "${RUNNER_JOB_WORKDIR}"$'\001'
}

@test "provision-job.sh ignores RUNNER_JOB_WORKDIR with the socket off" {
  export RUNNER_JOB_WORKDIR="${RUNNER_WORK_ROOT}/jit-job-abc.0123abcd"
  export RUNNER_DOCKER_SOCKET=''
  run "${SCRIPT}" job-abc "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  grep -qxF -- run "${CAP}"
  ! grep -qxF -- '-v' "${CAP}" || false
  [ ! -e "${MODE_CAP}" ]
  [ ! -e "${RUNNER_JOB_WORKDIR}" ]
}

@test "provision-job.sh rejects a socket workdir containing a dot component" {
  socket_job
  assert_invalid_workdir "${RUNNER_WORK_ROOT}/./jit-job-abc.0123abcd"
}

@test "provision-job.sh keeps a fresh socket work root private" {
  socket_job
  rmdir -- "${RUNNER_WORK_ROOT}"

  run "${SCRIPT}" job-abc "$(jit_file ENC)" img

  [ "${status}" -eq 0 ]
  [ "$(stat -c %a -- "${RUNNER_WORK_ROOT}")" = 700 ]
  [ ! -e "${RUNNER_JOB_WORKDIR}" ]
}

# --- #180 peak VRAM in the ledger -------------------------------------------
# A job pinned to a GPU records that GPU's index, the VRAM it was charged, and the
# peak VRAM in use on that GPU while it ran. The peak is for the WHOLE GPU (a
# per-job figure is not attributable: Vulkan/graphics contexts such as
# Isaac/Kit do not show in --query-compute-apps). nvidia-smi is a PATH stub.

make_nvidia_smi() {
  cat >"${STUB}/nvidia-smi" <<EOF2
#!/usr/bin/env bash
printf '%s\n' "\$@" >> "${WORK}/nvidia-smi.args"
printf '%s\n' "${1}"
exit ${2:-0}
EOF2
  chmod +x "${STUB}/nvidia-smi"
}

@test "provision-job.sh records the GPU, charged VRAM and GPU peak VRAM in the ledger (#180)" {
  make_nvidia_smi 4096
  jf=$(jit_file ENC)
  RUNNER_GPU=1 RUNNER_VRAM_GB=8 run "${SCRIPT}" job-vram "${jf}" img
  [ "${status}" -eq 0 ]
  grep -q 'job_id=job-vram' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'gpu_index=1' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'vram_charged_gb=8' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'gpu_used_peak_mib=4096' "${RUNNER_HISTORY_LEDGER}"
  # The sampler reads the chosen GPU only.
  grep -qxF -- '--query-gpu=memory.used' "${WORK}/nvidia-smi.args"
  grep -A1 -xF -- '-i' "${WORK}/nvidia-smi.args" | grep -qxF -- '1'
}

@test "provision-job.sh records no GPU fields and never runs nvidia-smi for a CPU job (#180)" {
  make_nvidia_smi 4096
  jf=$(jit_file ENC)
  RUNNER_GPU='' run "${SCRIPT}" job-cpu "${jf}" img
  [ "${status}" -eq 0 ]
  grep -q 'job_id=job-cpu' "${RUNNER_HISTORY_LEDGER}"
  ! grep -q 'gpu_index=' "${RUNNER_HISTORY_LEDGER}" || return 1
  ! grep -q 'gpu_used_peak_mib=' "${RUNNER_HISTORY_LEDGER}" || return 1
  [ ! -e "${WORK}/nvidia-smi.args" ]
}

@test "provision-job.sh still runs and records the job when the VRAM sampler fails (#180)" {
  make_nvidia_smi 'NVIDIA-SMI has failed' 9
  jf=$(jit_file ENC)
  RUNNER_GPU=0 RUNNER_VRAM_GB=4 run "${SCRIPT}" job-nosmi "${jf}" img
  [ "${status}" -eq 0 ]
  grep -q 'job_id=job-nosmi' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'gpu_index=0' "${RUNNER_HISTORY_LEDGER}"
  grep -q $'gpu_used_peak_mib=\tvram_peak_scope=whole_gpu' "${RUNNER_HISTORY_LEDGER}"
  # Teardown still happened.
  run bash -c "ls -d '${RUNNER_WORK_ROOT}'/jit-job-nosmi.* 2>/dev/null | wc -l"
  [ "${output}" = "0" ]
}

@test "provision-job.sh keeps the job's exit status when it records GPU fields (#180)" {
  make_nvidia_smi 2048
  export CLI_RC=5
  jf=$(jit_file ENC)
  RUNNER_GPU=0 RUNNER_VRAM_GB=2 run "${SCRIPT}" job-vfail "${jf}" img
  [ "${status}" -eq 5 ]
  grep -q 'exit_status=5' "${RUNNER_HISTORY_LEDGER}"
  grep -q 'gpu_used_peak_mib=2048' "${RUNNER_HISTORY_LEDGER}"
}

@test "provision-job.sh keeps the peak observed during a GPU job" {
  cat >"${STUB}/nvidia-smi" <<EOF2
#!/usr/bin/env bash
if [[ -e "${WORK}/running" ]]; then
  printf '4096\n'
else
  printf '1024\n'
fi
EOF2
  cat >"${STUB}/docker" <<EOF2
#!/usr/bin/env bash
touch "${WORK}/running"
for _ in {1..100}; do
  if grep -qx 4096 "${RUNNER_WORK_ROOT}"/jit-job-peak.*.vram.* 2>/dev/null; then
    rm "${WORK}/running"
    exit 0
  fi
  sleep 0.02
done
exit 1
EOF2
  chmod +x "${STUB}/nvidia-smi" "${STUB}/docker"
  export RUNNER_VRAM_SAMPLE_INTERVAL=0.01
  RUNNER_GPU=0 RUNNER_VRAM_GB=4 run "${SCRIPT}" job-peak "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  grep -q $'gpu_used_peak_mib=4096\tvram_peak_scope=whole_gpu' "${RUNNER_HISTORY_LEDGER}"
  [ -z "$(find "${RUNNER_WORK_ROOT}" -name '*.vram.*' -print)" ]
}

@test "provision-job.sh still runs if the VRAM sample file cannot be created" {
  local real_mktemp
  real_mktemp=$(command -v mktemp)
  cat >"${STUB}/mktemp" <<EOF2
#!/usr/bin/env bash
[[ \$* != *.vram.* ]] || exit 1
exec ${real_mktemp} "\$@"
EOF2
  chmod +x "${STUB}/mktemp"
  RUNNER_GPU=0 RUNNER_VRAM_GB=4 run "${SCRIPT}" job-no-file "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  [ -s "${CAP}" ]
  grep -q $'gpu_used_peak_mib=\tvram_peak_scope=whole_gpu' "${RUNNER_HISTORY_LEDGER}"
  [ -z "$(find "${RUNNER_WORK_ROOT}" -mindepth 1 -print)" ]
}

@test "provision-job.sh marks an unpinned VRAM fallback peak unavailable" {
  RUNNER_GPU='' RUNNER_VRAM_GB=unknown run "${SCRIPT}" job-unknown "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  grep -q $'gpu_used_peak_mib=\tvram_peak_scope=unavailable' "${RUNNER_HISTORY_LEDGER}"
}

# The charged VRAM reaches the job container (#185): both vars are engine flags
# placed before the image; an unpinned job gets only "unknown"; a cpu job none.
# Argv is one token per line in ${CAP}; the image is the last positional "img".

vram_env_before_image() {
  awk -v want="$1" '
    !done && $0 == "img" { done = 1 }
    !done && prev == "--env" && $0 == want { found = 1 }
    { prev = $0 }
    END { exit (found && done) ? 0 : 1 }
  ' "${CAP}"
}

@test "provision-job.sh passes RUNNER_VRAM_GB and RUNNER_VRAM_TOTAL_GB to the engine argv (#185)" {
  make_nvidia_smi 1024
  RUNNER_GPU=1 RUNNER_VRAM_GB=8 RUNNER_VRAM_TOTAL_GB=31 \
    run "${SCRIPT}" job-vramenv "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  vram_env_before_image 'RUNNER_VRAM_GB=8'
  vram_env_before_image 'RUNNER_VRAM_TOTAL_GB=31'
}

@test "provision-job.sh passes only an unknown budget for an unpinned job and nothing for a cpu job (#185)" {
  RUNNER_GPU='' RUNNER_VRAM_GB=unknown RUNNER_VRAM_TOTAL_GB='' \
    run "${SCRIPT}" job-vramunk "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  vram_env_before_image 'RUNNER_VRAM_GB=unknown'
  [ "$(grep -c '^RUNNER_VRAM_' "${CAP}")" -eq 1 ]
  rm -f "${CAP}"
  RUNNER_GPU='' RUNNER_VRAM_GB='' RUNNER_VRAM_TOTAL_GB='' \
    run "${SCRIPT}" job-vramcpu "$(jit_file ENC)" img
  [ "${status}" -eq 0 ]
  [ -s "${CAP}" ]
  ! grep -q '^RUNNER_VRAM_' "${CAP}" || return 1
}
