#!/usr/bin/env bash
# List local runner directories and their GitHub-side online status.
# Use --watch for periodic refresh with row-level diff highlighting.
set -euo pipefail

# shellcheck source=SCRIPTDIR/../lib/common.sh
source "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")/../lib/common.sh"

WATCH=0
INTERVAL=5
COLOR="auto"
USE_ANSI=0
CHECK=0
JSON=0
# Hosts whose scale-set listeners are shown (#207): parallel arrays of a display
# name and the ssh arguments for it ("local" = this machine). Empty = local only.
HOST_NAMES=()
HOST_SSH=()

usage() {
  cat <<EOF
Usage: $(basename "$0") [-w] [-i SECONDS] [--no-color] [-c|--check] [--json]
                 [--host TARGET]... [--hosts-file FILE]

Options:
  -w, --watch              Refresh continuously (Ctrl-C to exit).
  -i, --interval SECONDS   Refresh interval for --watch (default: ${INTERVAL}).
      --no-color           Disable color output (also honors NO_COLOR).
  -c, --check              Health-check mode: print the table (or --json) once,
                           then exit non-zero if any runner is unhealthy (not
                           online, or its local service is not running). Suited
                           to cron / monitoring; pipe the exit code to alerting.
      --json               Emit machine-readable JSON instead of the table
                           (single shot; ignores --watch).
      --host TARGET        Also show the scale-set listeners of TARGET, probed
                           over ssh (repeatable; "local" = this machine).
                           Without --host / --hosts-file only this machine is
                           shown.
      --hosts-file FILE    Read hosts from FILE: one per line, "<name> [ssh
                           args...]" (e.g. "box -J jump user@box"); blank and
                           # lines are skipped. Default: \$STATUS_HOSTS_FILE.
                           Keep this file outside the repo: it names hosts.
  -h, --help               Show this help.

The LISTENERS section reads systemd on each host (GitHub does not list idle
scale-set listeners): up = active, paused = stopped and disabled/masked on
purpose, down = stopped but still enabled, unreachable = ssh failed.
--check also fails on a down listener or an unreachable host. --json covers
only the runner table.
EOF
}

parse_args() {
  while [[ $# -gt 0 ]]; do
    case $1 in
      -w|--watch) WATCH=1; shift ;;
      -i|--interval)
        [[ $# -ge 2 ]] || { echo "missing value for $1" >&2; exit 1; }
        [[ $2 =~ ^[0-9]+$ ]] || { echo "interval must be a positive integer" >&2; exit 1; }
        INTERVAL=$2; shift 2 ;;
      --no-color) COLOR="never"; shift ;;
      -c|--check) CHECK=1; shift ;;
      --json)     JSON=1; shift ;;
      --host)
        [[ $# -ge 2 ]] || { echo "missing value for $1" >&2; exit 1; }
        add_host_arg "$2"; shift 2 ;;
      --hosts-file)
        [[ $# -ge 2 ]] || { echo "missing value for $1" >&2; exit 1; }
        load_hosts_file "$2" || exit 1
        shift 2 ;;
      -h|--help) usage; exit 0 ;;
      *) echo "unknown option: $1" >&2; usage >&2; exit 1 ;;
    esac
  done
}

setup_colors() {
  local use=0
  # U6: honor the cross-tool NO_COLOR convention, overriding tty auto-detect.
  [[ -n ${NO_COLOR:-} ]] && COLOR="never"
  case ${COLOR} in
    always) use=1 ;;
    never) use=0 ;;
    auto) [[ -t 1 ]] && use=1 ;;
  esac
  # Expose the same gate for non-SGR ANSI control sequences (e.g. the
  # --watch clear-screen). UX: --no-color / NO_COLOR / non-TTY all suppress
  # raw escapes, not just colors, so piped/captured output stays clean.
  USE_ANSI=${use}
  if (( use )); then
    C_RESET=$'\033[0m'
    C_BOLD=$'\033[1m'
    C_DIM=$'\033[2m'
    C_GREEN=$'\033[32m'
    C_RED=$'\033[31m'
    C_YELLOW=$'\033[33m'
    C_HL=$'\033[7m'
  else
    C_RESET="" C_BOLD="" C_DIM="" C_GREEN="" C_RED="" C_YELLOW="" C_HL=""
  fi
}

state_color() {
  case $1 in
    running|online|public-ok|gate-ok|up) printf '%s' "${C_GREEN}" ;;
    stopped|offline|public-BLOCKED|gate-WEAK|down|unreachable) printf '%s' "${C_RED}" ;;
    *) printf '%s' "${C_YELLOW}" ;;
  esac
}

# Print one state cell with color, padded to $1 visible characters.
print_state() {
  local width=$1 text=$2
  local pad=$(( width - ${#text} ))
  (( pad < 0 )) && pad=0
  printf '%s%s%s%*s' "$(state_color "${text}")" "${text}" "${C_RESET}" "${pad}" ""
}

collect_rows() {
  local scope org name scope_id
  # runner_dir (4th field) is unused here; the underscore discards it
  # while keeping positional alignment with list_runners' contract.
  while IFS=$'\t' read -r scope org name _ scope_id; do
    local svc_state="stopped"
    if runner_service_running "${name}"; then
      svc_state="running"
    fi

    # One call to GitHub for both status and labels; this script owns the
    # display vocabulary, the adapter only reports what GitHub said:
    #   exit 0 -> "<status>\t<labels>"   exit 2 -> not-found   exit 1 -> n/a
    local gh_state public_state gate_state labels row rc
    row=$(github_runner_status "$(runner_api_base "${scope}" "${org}" "${scope_id}")" "${name}")
    rc=$?
    case ${rc} in
      0) IFS=$'\t' read -r gh_state labels <<<"${row}" ;;
      2) gh_state="not-found"; labels="" ;;
      *) gh_state="n/a";       labels="" ;;
    esac

    if [[ ${scope} == "org" ]]; then
      # Check Default runner-group public-repo dispatch flag. Without this
      # flag set true, public-repo workflows silently stay queued even
      # when the runner is online + idle (see lib/common.sh enable_public_
      # repos_dispatch comment + #6). Surfaces as a column here so the
      # mismatch is visible at a glance.
      local flag
      flag=$(github_public_dispatch_status "${org}")
      case ${flag} in
        true)  public_state="public-ok" ;;
        false) public_state="public-BLOCKED" ;;
        *)     public_state="n/a" ;;
      esac

      # #48: the complementary protection to public-repo dispatch is the
      # org's fork-PR approval gate. Surface it next to PUBLIC-DISPATCH so a
      # one-sided configuration (dispatch open, gate weak) is visible here and
      # cannot drift silently. "all_external_contributors" is the safe policy.
      local gate
      gate=$(github_fork_pr_approval_policy "${org}")
      case ${gate} in
        all_external_contributors) gate_state="gate-ok" ;;
        "")                        gate_state="n/a" ;;
        *)                         gate_state="gate-WEAK" ;;
      esac
    else
      # Repo-scoped runners don't have a runner-group flag; the
      # public/private decision is per-repo visibility.
      public_state="-"
      gate_state="-"
    fi
    [[ -z ${labels} ]] && labels="-"

    printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\n' \
      "${name}" "${scope}" "${svc_state}" "${gh_state}" \
      "${public_state}" "${gate_state}" "${labels}"
  done < <(list_runners)
}

# --- Scale-set listeners (#207) -------------------------------------------
# GitHub's runners API does not list an idle scale-set listener, so the state
# comes from systemd on each host. A type is "configured" when its
# ${LISTENER_ETC}/<type>.env exists (written by deploy-listener.sh); the legacy
# single-listener scaleset-listener.env is not a type.

add_host_arg() {
  HOST_NAMES+=("$1")
  HOST_SSH+=("$1")
}

# One host per line: "<name> [ssh args...]"; no ssh args = ssh to <name>.
load_hosts_file() {
  local file=$1 name rest
  [[ -f ${file} ]] || { echo "hosts file not found: ${file}" >&2; return 1; }
  while read -r name rest || [[ -n ${name} ]]; do
    [[ -z ${name} || ${name} == \#* ]] && continue
    HOST_NAMES+=("${name}")
    HOST_SSH+=("${rest:-${name}}")
  done < "${file}"
}

# Print "<type>\t<is-active>\t<is-enabled>\t<jobs>" per configured type.
# Self-contained (no other helper, no globals but LISTENER_ETC) because it is
# also shipped to remote hosts with declare -f, where LISTENER_ETC is unset and
# the deploy default applies.
listener_probe() {
  local etc=${LISTENER_ETC:-/etc/github-runner-listener} f type active enabled n
  for f in "${etc}"/*.env; do
    [[ -e ${f} ]] || continue
    type=${f##*/}
    type=${type%.env}
    [[ ${type} == scaleset-listener ]] && continue
    active=$(systemctl is-active "scaleset-listener@${type}" 2>/dev/null) || true
    enabled=$(systemctl is-enabled "scaleset-listener@${type}" 2>/dev/null) || true
    n=$(docker ps -q --filter "label=managed-by=github-runner-listener-${type}" 2>/dev/null | wc -l) || n="?"
    printf '%s\t%s\t%s\t%s\n' "${type}" "${active:-unknown}" "${enabled:-unknown}" "${n//[[:space:]]/}"
  done
}

# up = running; paused = stopped on purpose (disabled or masked); down =
# stopped while still enabled, i.e. it should be running and is not.
listener_state() {
  case $1 in
    active|activating|reloading) echo up ;;
    *)
      case $2 in
        disabled|masked|masked-runtime) echo paused ;;
        *) echo down ;;
      esac ;;
  esac
}

# Rows "<host>\t<type>\t<state>\t<jobs>" for one host.
probe_host() {
  local name=$1 target=$2 out="" rc=0 type active enabled n
  if [[ ${target} == local ]]; then
    out=$(listener_probe)
  else
    local -a args
    read -r -a args <<<"${target}"
    out=$(ssh -o BatchMode=yes -o ConnectTimeout=5 "${args[@]}" bash -s \
      <<<"$(declare -f listener_probe); listener_probe" 2>/dev/null) || rc=$?
  fi
  if (( rc != 0 )); then
    printf '%s\t-\tunreachable\t-\n' "${name}"
    return 0
  fi
  if [[ -z ${out} ]]; then
    printf '%s\t-\tnone\t-\n' "${name}"
    return 0
  fi
  while IFS=$'\t' read -r type active enabled n; do
    printf '%s\t%s\t%s\t%s\n' "${name}" "${type}" "$(listener_state "${active}" "${enabled}")" "${n}"
  done <<<"${out}"
}

# Probe every host in parallel (one ssh timeout bounds the wait), print in the
# order given. No host given = this machine only.
collect_listener_rows() {
  local -a names=("${HOST_NAMES[@]}") targets=("${HOST_SSH[@]}")
  if (( ${#names[@]} == 0 )); then
    names=(local)
    targets=(local)
  fi
  local dir i
  dir=$(mktemp -d)
  for i in "${!names[@]}"; do
    probe_host "${names[i]}" "${targets[i]}" > "${dir}/${i}" &
  done
  wait
  for i in "${!names[@]}"; do
    cat "${dir}/${i}"
  done
  rm -rf "${dir}"
}

render_listener_table() {
  local rows=$1 host type state n
  printf '\n%sLISTENERS%s\n' "${C_BOLD}" "${C_RESET}"
  printf '%s%-20s %-8s %-12s %s%s\n' "${C_BOLD}" "HOST" "TYPE" "STATE" "JOBS" "${C_RESET}"
  printf '%-20s %-8s %-12s %s\n' "----" "----" "-----" "----"
  while IFS=$'\t' read -r host type state n; do
    [[ -z ${host} ]] && continue
    printf '%-20s %-8s ' "${host}" "${type}"
    print_state 12 "${state}"
    printf ' %s\n' "${n}"
  done <<<"${rows}"
}

count_unhealthy_listeners() {
  local rows=$1 n=0 host type state _
  while IFS=$'\t' read -r host type state _; do
    [[ ${state} == down || ${state} == unreachable ]] && n=$(( n + 1 ))
  done <<<"${rows}"
  printf '%s' "${n}"
}

render_header() {
  printf '%sEvery %ss: %s runners%s  %s\n\n' \
    "${C_DIM}" "${INTERVAL}" "$(hostname)" "${C_RESET}" "$(date '+%Y-%m-%d %H:%M:%S')"
}

render_table() {
  local rows=$1 prev=$2
  printf '%s%-40s %-10s %-10s %-10s %-16s %-14s %s%s\n' "${C_BOLD}" \
    "NAME" "SCOPE" "LOCAL-SVC" "GITHUB" "PUBLIC-DISPATCH" "APPROVAL-GATE" "LABELS" "${C_RESET}"
  printf '%-40s %-10s %-10s %-10s %-16s %-14s %s\n' \
    "----" "-----" "---------" "------" "---------------" "-------------" "------"

  if [[ -z ${rows} ]]; then
    printf '%s(no runners found in %s)%s\n' "${C_DIM}" "${RUNNER_HOME}" "${C_RESET}"
    return
  fi

  local name scope svc gh public gate labels line changed hl rst
  while IFS=$'\t' read -r name scope svc gh public gate labels; do
    line="${name}"$'\t'"${scope}"$'\t'"${svc}"$'\t'"${gh}"$'\t'"${public}"$'\t'"${gate}"$'\t'"${labels}"
    changed=0
    if (( WATCH )) && [[ -n ${prev} ]] && ! grep -qxF -- "${line}" <<<"${prev}"; then
      changed=1
    fi
    hl=""; rst=""
    (( changed )) && { hl="${C_HL}"; rst="${C_RESET}"; }

    printf '%s%-40s %-10s ' "${hl}" "${name}" "${scope}"
    print_state 10 "${svc}"; printf ' '
    print_state 10 "${gh}"; printf ' '
    print_state 16 "${public}"; printf ' '
    print_state 14 "${gate}"; printf ' %s' "${labels}"
    printf '%s\n' "${rst}"
  done <<<"${rows}"
}

# Emit the collected rows as a JSON array, one object per runner. Stays jq-less
# (the project deliberately avoids a jq dependency); field values are drawn from
# a constrained vocabulary (states) plus agent names / labels, so a minimal
# escape of backslash and double-quote is sufficient. #52.
json_escape() {
  local s=$1
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  printf '%s' "${s}"
}

emit_json() {
  local rows=$1 first=1
  local name scope svc gh public gate labels
  printf '['
  while IFS=$'\t' read -r name scope svc gh public gate labels; do
    [[ -z ${name} ]] && continue
    (( first )) || printf ','
    first=0
    printf '{"name":"%s","scope":"%s","local_svc":"%s","github":"%s","public_dispatch":"%s","approval_gate":"%s","labels":"%s"}' \
      "$(json_escape "${name}")" "$(json_escape "${scope}")" \
      "$(json_escape "${svc}")" "$(json_escape "${gh}")" \
      "$(json_escape "${public}")" "$(json_escape "${gate}")" \
      "$(json_escape "${labels}")"
  done <<<"${rows}"
  printf ']\n'
}

# Count runners that are NOT healthy. Healthy = local service running AND the
# GitHub side reports online. Anything else (offline / not-found / n/a, or a
# stopped service) is unhealthy. #52.
count_unhealthy() {
  local rows=$1 n=0
  local name scope svc gh public gate labels
  while IFS=$'\t' read -r name scope svc gh public gate labels; do
    [[ -z ${name} ]] && continue
    if [[ ${svc} != "running" || ${gh} != "online" ]]; then
      n=$(( n + 1 ))
    fi
  done <<<"${rows}"
  printf '%s' "${n}"
}

# The runner table, or the no-RUNNER_HOME notice when there is no legacy
# runner state on this machine (a listener-only host).
render_runners() {
  local rows=$1 prev=$2
  if [[ -d ${RUNNER_HOME} ]]; then
    render_table "${rows}" "${prev}"
  else
    echo "no ${RUNNER_HOME} directory. run ./script/init.sh first."
  fi
}

runner_rows() {
  [[ -d ${RUNNER_HOME} ]] && collect_rows
  return 0
}

main() {
  parse_args "$@"
  if (( ${#HOST_NAMES[@]} == 0 )) && [[ -n ${STATUS_HOSTS_FILE:-} ]]; then
    load_hosts_file "${STATUS_HOSTS_FILE}" || exit 1
  fi
  setup_colors

  # --json covers the runner table only; an absent RUNNER_HOME is an empty
  # array and, with --check, a clean pass.
  if (( JSON )); then
    local rows; rows=$(runner_rows)
    if [[ -d ${RUNNER_HOME} ]]; then emit_json "${rows}"; else echo '[]'; fi
    if (( CHECK )); then
      local bad; bad=$(count_unhealthy "${rows}")
      if (( bad > 0 )); then
        echo "health-check: ${bad} runner(s) unhealthy" >&2
        exit 1
      fi
      echo "health-check: all runners healthy" >&2
    fi
    exit 0
  fi

  # --check is single-shot (a --watch loop has no exit code to act on).
  if (( CHECK )); then
    local rows lrows bad lbad
    rows=$(runner_rows)
    lrows=$(collect_listener_rows)
    render_runners "${rows}" ""
    render_listener_table "${lrows}"
    bad=$(count_unhealthy "${rows}")
    lbad=$(count_unhealthy_listeners "${lrows}")
    (( bad > 0 )) && echo "health-check: ${bad} runner(s) unhealthy" >&2
    (( lbad > 0 )) && echo "health-check: ${lbad} listener(s) unhealthy" >&2
    if (( bad + lbad > 0 )); then
      exit 1
    fi
    echo "health-check: all runners healthy" >&2
    exit 0
  fi

  if (( WATCH )); then
    trap 'printf "\n"; exit 0' INT TERM
    local prev_rows="" rows lrows
    while :; do
      rows=$(runner_rows)
      lrows=$(collect_listener_rows)
      # Gate the cursor-home + clear-screen the same way SGR colors are
      # gated (setup_colors' USE_ANSI): a raw escape into a pipe / non-TTY
      # or under --no-color would corrupt captured output.
      (( USE_ANSI )) && printf '\033[H\033[2J'
      render_header
      render_runners "${rows}" "${prev_rows}"
      render_listener_table "${lrows}"
      prev_rows=${rows}
      sleep "${INTERVAL}"
    done
  else
    render_runners "$(runner_rows)" ""
    render_listener_table "$(collect_listener_rows)"
  fi
}

if [[ "${BASH_SOURCE[0]:-}" == "${0}" ]]; then
  main "$@"
fi
