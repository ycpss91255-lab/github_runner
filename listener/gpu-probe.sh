#!/usr/bin/env bash
# gpu-probe.sh -- per-GPU VRAM reading for shared-GPU admission (#180, ADR-0007).
#
# Emits one line per GPU on stdout for the Go listener's CommandGPUProbe, which
# derives each GPU's budget and runs the admission arithmetic. Host inspection
# is bash's job (ADR-0003); Go holds only the numbers.
#
# Contract (MiB, as nvidia-smi reports them):
#   gpu <index> <minor> <total_mib> <used_mib> <free_mib>
#
# The device minor (the N in /dev/nvidiaN) comes from the driver's per-GPU
# proc file, matched by PCI bus id: nvidia-smi 610 dropped the minor_number
# query field, and a probe that always fails pins every job to a whole GPU
# (#210). GPU_PROBE_PROC_ROOT overrides the proc directory for tests.
#
# A failing or missing nvidia-smi, or a GPU without a readable minor, exits
# non-zero with nothing on stdout, so the Go side errors and falls back to
# whole-GPU admission.
set -euo pipefail

proc_root=${GPU_PROBE_PROC_ROOT:-/proc/driver/nvidia/gpus}

csv=$(timeout -k 1s 4s nvidia-smi --query-gpu=index,pci.bus_id,memory.total,memory.used,memory.free \
  --format=csv,noheader,nounits)

# gpu_minor <bus id as nvidia-smi prints it>: the Device Minor from the proc
# file. nvidia-smi pads the PCI domain to 8 hex digits in upper case; the proc
# directory uses 4 digits in lower case.
gpu_minor() {
  local bus=${1,,} minor
  bus=${bus: -12}
  minor=$(awk -F: '/^Device Minor/ { gsub(/[[:space:]]/, "", $2); print $2 }' \
    "${proc_root}/${bus}/information" 2>/dev/null) || return 1
  [[ ${minor} =~ ^[0-9]+$ ]] || return 1
  printf '%s' "${minor}"
}

# Collect every line first, so a GPU without a minor fails the whole probe
# with nothing on stdout rather than a partial list.
out=""
while IFS=', ' read -r index bus total used free; do
  [[ -n "${index}" ]] || continue
  if ! minor=$(gpu_minor "${bus}"); then
    printf 'FAIL: no device minor for GPU %s (bus %s) under %s\n' "${index}" "${bus}" "${proc_root}" >&2
    exit 1
  fi
  out+="gpu ${index} ${minor} ${total} ${used} ${free}"$'\n'
done <<<"${csv}"
printf '%s' "${out}"
