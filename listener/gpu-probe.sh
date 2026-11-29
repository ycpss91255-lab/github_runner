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
# A failing or missing nvidia-smi exits non-zero with nothing on stdout, so the
# Go side errors and falls back to whole-GPU admission.
set -euo pipefail

csv=$(timeout -k 1s 4s nvidia-smi --query-gpu=index,minor_number,memory.total,memory.used,memory.free \
  --format=csv,noheader,nounits)

while IFS=', ' read -r index minor total used free; do
  [[ -n "${index}" ]] || continue
  printf 'gpu %s %s %s %s %s\n' "${index}" "${minor}" "${total}" "${used}" "${free}"
done <<<"${csv}"
