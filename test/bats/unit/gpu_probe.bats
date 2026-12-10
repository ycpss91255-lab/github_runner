#!/usr/bin/env bats
# Unit tests for listener/gpu-probe.sh, the per-GPU VRAM reader for shared-GPU
# admission (#180). It only reads: one `gpu <index> <minor> <total_mib> <used_mib>
# <free_mib>` line per GPU for the Go CommandGPUProbe, which does the math
# (ADR-0003). nvidia-smi is a PATH stub and the driver's per-GPU proc files are
# a fixture tree (GPU_PROBE_PROC_ROOT), so no GPU is needed. The device minor
# comes from the proc file because nvidia-smi 610 dropped the minor_number
# query field (#210).

setup() {
  SCRIPT="${BATS_TEST_DIRNAME}/../../../listener/gpu-probe.sh"
  STUB=$(mktemp -d)
  ARGS="${STUB}/nvidia-smi.args"
  PATH="${STUB}:/bin:/usr/bin"
  export GPU_PROBE_PROC_ROOT="${STUB}/gpus"
}

# make_proc_gpu <bus id as /proc names it> <minor>: the driver's per-GPU
# information file, with the Device Minor line the probe reads.
make_proc_gpu() {
  mkdir -p "${GPU_PROBE_PROC_ROOT}/$1"
  printf 'Model: \t\t NVIDIA Test\nDevice Minor: \t %s\nBus Location: \t %s\n' "$2" "$1" \
    >"${GPU_PROBE_PROC_ROOT}/$1/information"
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

@test "gpu-probe prints one gpu line per GPU with the minor from the driver proc file" {
  make_nvidia_smi 0 '0, 00000000:01:00.0, 32607, 1024, 31583\n1, 00000000:A1:00.0, 16380, 0, 16380\n'
  make_proc_gpu 0000:01:00.0 4
  make_proc_gpu 0000:a1:00.0 0
  run bash "${SCRIPT}"
  [ "${status}" -eq 0 ]
  [ "${lines[0]}" = "gpu 0 4 32607 1024 31583" ]
  [ "${lines[1]}" = "gpu 1 0 16380 0 16380" ]
  [ "${#lines[@]}" -eq 2 ]
}

@test "gpu-probe queries index, bus id and memory in csv without header or units" {
  make_nvidia_smi 0 '0, 00000000:01:00.0, 32607, 1024, 31583\n'
  make_proc_gpu 0000:01:00.0 0
  run bash "${SCRIPT}"
  [ "${status}" -eq 0 ]
  grep -qxF -- '--query-gpu=index,pci.bus_id,memory.total,memory.used,memory.free' "${ARGS}"
  ! grep -q minor_number "${ARGS}"
  grep -qxF -- '--format=csv,noheader,nounits' "${ARGS}"
}

@test "gpu-probe exits non-zero with no gpu line when a GPU has no driver proc file" {
  make_nvidia_smi 0 '0, 00000000:01:00.0, 32607, 1024, 31583\n'
  run bash "${SCRIPT}"
  [ "${status}" -ne 0 ]
  [[ "${output}" != *"gpu "* ]]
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
