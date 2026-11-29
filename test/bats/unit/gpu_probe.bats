#!/usr/bin/env bats
# Unit tests for listener/gpu-probe.sh, the per-GPU VRAM reader for shared-GPU
# admission (#180). It only reads: one `gpu <index> <minor> <total_mib> <used_mib>
# <free_mib>` line per GPU for the Go CommandGPUProbe, which does the math
# (ADR-0003). nvidia-smi is a PATH stub, so no GPU is needed.

setup() {
  SCRIPT="${BATS_TEST_DIRNAME}/../../../listener/gpu-probe.sh"
  STUB=$(mktemp -d)
  ARGS="${STUB}/nvidia-smi.args"
  PATH="${STUB}:/bin:/usr/bin"
}

teardown() { rm -rf "${STUB}"; }

# make_nvidia_smi <exit status> <csv output>: a stub that records its argv and
# prints the CSV the real nvidia-smi query prints.
make_nvidia_smi() {
  cat >"${STUB}/nvidia-smi" <<EOF2
#!/usr/bin/env bash
printf '%s\n' "\$@" >> "${ARGS}"
printf '%b' '$2'
exit $1
EOF2
  chmod +x "${STUB}/nvidia-smi"
}

@test "gpu-probe prints one gpu line per GPU from the nvidia-smi query" {
  make_nvidia_smi 0 '0, 4, 32607, 1024, 31583\n1, 0, 16380, 0, 16380\n'
  run bash "${SCRIPT}"
  [ "${status}" -eq 0 ]
  [ "${lines[0]}" = "gpu 0 4 32607 1024 31583" ]
  [ "${lines[1]}" = "gpu 1 0 16380 0 16380" ]
  [ "${#lines[@]}" -eq 2 ]
}

@test "gpu-probe queries index and memory in csv without header or units" {
  make_nvidia_smi 0 '0, 4, 32607, 1024, 31583\n'
  run bash "${SCRIPT}"
  [ "${status}" -eq 0 ]
  grep -qxF -- '--query-gpu=index,minor_number,memory.total,memory.used,memory.free' "${ARGS}"
  grep -qxF -- '--format=csv,noheader,nounits' "${ARGS}"
}

@test "gpu-probe exits non-zero when nvidia-smi fails" {
  [ -f "${SCRIPT}" ]
  make_nvidia_smi 9 'NVIDIA-SMI has failed\n'
  run bash "${SCRIPT}"
  [ "${status}" -ne 0 ]
  [[ "${output}" != *"gpu "* ]]
}

@test "gpu-probe exits non-zero when nvidia-smi is absent" {
  [ -f "${SCRIPT}" ]
  run bash "${SCRIPT}"
  [ "${status}" -ne 0 ]
}
