#!/usr/bin/env bash
# Seams behind the one interactive deploy command (script/deploy-listener.sh)
# and its teardown counterpart (script/teardown-listener.sh).
# shellcheck shell=bash
# The paths listener_deploy_paths derives are consumed by the two entry scripts
# that source this file, so shellcheck cannot see their use from here -- the
# same reason lib/common.sh carries this waiver.
# shellcheck disable=SC2034
#
# WHY THIS EXISTS. Standing a listener up was a multi-step manual runbook --
# build, install, create a service user, write a 0600 environment file, install
# a systemd unit, enable it, start it -- and a runbook is a thing people mean to
# follow. Nothing had ever been deployed. Each step is a function here, and each
# function reports what it did or why it skipped, so the entry script reads as a
# sequence of announcements rather than a wall of inline commands, and a re-run
# can say "already in place" instead of failing.
#
# THE ADAPTER SEAM. Every external command reaches the host through a single
# leading-underscore wrapper, the same idiom lib/common.sh uses for _gh: tests
# redefine the wrapper and never touch real systemd, real users, a real install
# prefix, or GitHub. The TTY check is a seam for the same reason -- all three
# branches of the confirmation must be reachable in a container that cannot
# allocate a pty.
#
# THIS FILE NEVER PARSES THE RUNNER-TYPE CONFIG. ADR-0003 makes the Go loader
# the authoritative parser. A second parser written in shell would be a copy
# that drifts, and it would drift on exactly the field (labels) that decides
# whether any job ever runs. So the labels are ASKED for, via
# `scaleset-admin show`. Writing a type entry (listener_write_type_config) is
# generation, not parsing, and stays here.

# The status that means "the admin tool itself could not be run", as opposed to
# any status the tool returns once it HAS run. 127 is the shell's own
# command-not-found value, so it reads the same way everywhere. Keeping the two
# apart is the whole point: a missing tool and a bad config are different faults
# with different fixes, and collapsing them told operators to go and debug a
# config file that was fine.
LISTENER_ADMIN_NOT_FOUND=127

# --- external adapters (shadowed wholesale by the tests) -------------------
_systemctl()      { command systemctl "$@"; }
_journalctl()     { command journalctl "$@"; }
_id()             { command id "$@"; }
_useradd()        { command useradd "$@"; }
_usermod()        { command usermod "$@"; }
_getent()         { command getent "$@"; }
_chown()          { command chown "$@"; }
# Whether a command is on PATH -- the same lookup the provisioner's
# runner_container_cli makes when it picks the engine.
_have()           { command -v "$1" >/dev/null 2>&1; }
_just()           { command just "$@"; }
# Refuses to run a binary that is not there, rather than letting the shell's
# own "command not found" be the only trace. The caller gets a status it can
# act on instead of a message it has to parse.
_scaleset_admin() {
  local bin=${SCALESET_ADMIN_BIN:-scaleset-admin}
  listener_admin_runnable "${bin}" || return "${LISTENER_ADMIN_NOT_FOUND}"
  command "${bin}" "$@"
}
# Whether an operator is there to answer a prompt.
_stdin_is_tty()   { [[ -t 0 ]]; }

# --- paths ------------------------------------------------------------------

# Derive every install path from the prefix and the config dir.
#
# It is a FUNCTION, not a block of assignments at source time, because the entry
# script parses --prefix / --etc AFTER sourcing this file. A path frozen at
# source time would silently ignore those flags and install to the default,
# which is the kind of failure that only shows up on someone else's machine.
listener_deploy_paths() {
  LISTENER_PREFIX="${LISTENER_PREFIX:-/opt/github-runner-listener}"
  LISTENER_ETC="${LISTENER_ETC:-/etc/github-runner-listener}"
  # Overridable so tests can install units without touching host systemd.
  LISTENER_UNIT_DIR="${LISTENER_UNIT_DIR:-/etc/systemd/system}"
  LISTENER_TEMPLATE_UNIT_NAME=scaleset-listener@.service
  LISTENER_UNIT_PATH="${LISTENER_UNIT_DIR}/${LISTENER_TEMPLATE_UNIT_NAME}"
  LISTENER_LEGACY_ENV_FILE="${LISTENER_ETC}/scaleset-listener.env"
  # The single-unit token checker uses the legacy file without selecting a type.
  LISTENER_ENV_FILE=${LISTENER_LEGACY_ENV_FILE}
  LISTENER_LEGACY_UNIT_NAME=scaleset-listener.service
  LISTENER_LEGACY_UNIT_PATH="${LISTENER_UNIT_DIR}/${LISTENER_LEGACY_UNIT_NAME}"
  LISTENER_BIN="${LISTENER_PREFIX}/bin/scaleset-listener"
  LISTENER_ADMIN_BIN="${LISTENER_PREFIX}/bin/scaleset-admin"
  # The CI-owned Docker GC (listener/docker-gc.sh): a shared oneshot service
  # and the daily timer that starts it, one pair per host.
  LISTENER_GC_SERVICE_NAME=scaleset-listener-gc.service
  LISTENER_GC_TIMER_NAME=scaleset-listener-gc.timer
  LISTENER_GC_SERVICE_PATH="${LISTENER_UNIT_DIR}/${LISTENER_GC_SERVICE_NAME}"
  LISTENER_GC_TIMER_PATH="${LISTENER_UNIT_DIR}/${LISTENER_GC_TIMER_NAME}"
}

# The name becomes both a path component and a systemd instance identifier.
# The legacy state tree already uses work and history directly under runners.
# The legacy environment file already uses scaleset-listener.env.
listener_valid_type_name() {
  local LC_ALL=C
  [[ $1 =~ ^[a-z0-9][a-z0-9_-]{0,62}$ && $1 != work && $1 != history && $1 != scaleset-listener ]]
}

listener_type_paths() {
  if ! listener_valid_type_name "$1"; then
    printf "FAIL: invalid runner type '%s': expected ^[a-z0-9][a-z0-9_-]{0,62}$ (work, history and scaleset-listener are reserved)\n" "$1" >&2
    return 1
  fi
  LISTENER_TYPE=$1
  LISTENER_ENV_FILE="${LISTENER_ETC}/${LISTENER_TYPE}.env"
  LISTENER_UNIT_NAME="scaleset-listener@${LISTENER_TYPE}.service"
  LISTENER_RUNNER_HOME="${LISTENER_PREFIX}/runners/${LISTENER_TYPE}"
  LISTENER_WORK_ROOT="${LISTENER_RUNNER_HOME}/work"
  # The unit's Environment=HOME (#186): a subdir, never RUNNER_HOME itself.
  LISTENER_HOME="${LISTENER_RUNNER_HOME}/home"
}

# --- the admin tool ---------------------------------------------------------
#
# WHY THIS EXISTS. The deploy command reads the runner-type config through
# `scaleset-admin show` (see the header: bash does not parse that file), so the
# tool is needed BEFORE every other step -- earlier than the local half that
# builds and installs it. A clean checkout has nothing built and nothing on
# PATH, so the "one command" could not run at all until someone had built the
# binary separately. That is the multi-step runbook it exists to replace.

# True when this name or path can actually be executed. `command -v` answers
# for both forms: a bare name is looked up on PATH, a path has to exist and be
# executable.
listener_admin_runnable() {
  local bin=${1:-${SCALESET_ADMIN_BIN:-scaleset-admin}}
  command -v "${bin}" >/dev/null 2>&1
}

# The build output directory, as the justfile's own BIN_DIR means it: a path
# RELATIVE to the repository root. Relative is the default and the sane value,
# because the build runs in a container with only the repository mounted -- an
# absolute path outside it is one the compiler cannot write to.
#
# Overridable for the same reason LISTENER_UNIT_DIR is: a test must be able to
# send the build somewhere throwaway instead of the checkout's own bin/.
listener_admin_build_dir_opt() { printf '%s\n' "${LISTENER_BIN_DIR:-bin}"; }

# The same directory as an absolute path, which is what the lookup needs.
listener_admin_build_dir() {
  local repo_root=$1 dir
  dir=$(listener_admin_build_dir_opt)
  case ${dir} in
    /*) printf '%s\n' "${dir}" ;;
    *)  printf '%s\n' "${repo_root}/${dir}" ;;
  esac
}

# What an operator whose admin tool is missing needs to read. It names the tool
# and how to get one, and says explicitly that the config is not the problem:
# the message it replaces ("could not read <config>") pointed at a perfectly
# good file (invariant 1 -- a failure names its real cause).
listener_admin_missing_msg() {
  local bin=${1:-${SCALESET_ADMIN_BIN:-scaleset-admin}}
  printf 'FAIL: the scale-set admin tool is missing: %s\n' "${bin}"
  printf '      The runner-type config is read through it, so nothing can be\n'
  printf '      planned or deployed without it. This is NOT a problem with the\n'
  printf '      config file.\n'
  printf '      Build it with:  just build-admin   (or put scaleset-admin on PATH)\n'
}

# Settle which scaleset-admin this run uses, building one if that is the only
# way to have one. Sets SCALESET_ADMIN_BIN in the CALLER's shell, so it must not
# be called in a subshell.
#
# Order, most specific first:
#   1. an explicit SCALESET_ADMIN_BIN -- an operator (or a test) who named a
#      binary is never second-guessed, and a named binary that is not there is
#      reported rather than quietly replaced with a different one;
#   2. this checkout's build output;
#   3. PATH;
#   4. `just build-admin`, the same recipe the local half already runs to build
#      the listener -- which is what makes the one command one command.
#
# The build output OUTRANKS PATH deliberately. The local half installs the
# listener built from THIS source tree, so the tool that reads the config has to
# be the one that matches it; a stale scaleset-admin left on PATH by another
# checkout would answer for a config schema this tree may no longer have.
listener_resolve_admin_bin() {
  local repo_root=$1 bin_dir built
  if [[ -n ${SCALESET_ADMIN_BIN:-} ]]; then
    listener_admin_runnable "${SCALESET_ADMIN_BIN}" && return 0
    listener_admin_missing_msg "${SCALESET_ADMIN_BIN}" >&2
    return "${LISTENER_ADMIN_NOT_FOUND}"
  fi

  bin_dir=$(listener_admin_build_dir "${repo_root}")
  built="${bin_dir}/scaleset-admin"
  if [[ -x ${built} ]]; then
    SCALESET_ADMIN_BIN=${built}
    return 0
  fi
  if listener_admin_runnable scaleset-admin; then
    SCALESET_ADMIN_BIN=$(command -v scaleset-admin)
    return 0
  fi

  # Announced, because a containerized Go build is not instant and a command
  # that goes quiet for a minute looks hung. The build's own chatter goes to
  # stderr so the plan on stdout stays the readable thing it is.
  echo "Building the scale-set admin tool (just build-admin); this is a first run."
  if _just --justfile "${repo_root}/justfile" --working-directory "${repo_root}" \
       "BIN_DIR=$(listener_admin_build_dir_opt)" build-admin >&2 \
       && [[ -x ${built} ]]; then
    SCALESET_ADMIN_BIN=${built}
    LISTENER_ADMIN_BUILT=1
    return 0
  fi
  listener_admin_missing_msg "${built}" >&2
  return "${LISTENER_ADMIN_NOT_FOUND}"
}

# --- interaction ------------------------------------------------------------

# Gate an action behind the operator's consent, with the same contract every
# destructive script in this repo carries:
#   --yes            -> proceed silently;
#   not a TTY, no -y -> refuse (exit 1), so nothing happens unattended;
#   otherwise        -> prompt; anything but y/yes aborts (exit 0).
listener_confirm() {
  local prompt=$1 ans
  (( ${LISTENER_YES:-0} )) && return 0
  if ! _stdin_is_tty; then
    echo "FAIL: non-interactive run requires --yes (stdin is not a TTY)" >&2
    exit 1
  fi
  read -r -p "${prompt}" ans
  case ${ans} in
    y|Y|yes|YES) return 0 ;;
    *) echo "Aborted."; exit 0 ;;
  esac
}

# Read the admin token into LISTENER_TOKEN without echoing it.
#
# Prompted, never a flag: a token in a flag is a token in the host process table
# (/proc/<pid>/cmdline is world-readable) and in the operator's shell history.
# The prompt goes to stderr so stdout stays consumable.
listener_prompt_secret() {
  printf '%s' "$1" >&2
  read -rs LISTENER_TOKEN
  printf '\n' >&2
}

# --- service user -----------------------------------------------------------

listener_service_user_exists() { _id -u "$1" >/dev/null 2>&1; }

# Create the unprivileged service user the unit runs as, or report that it is
# already there. The account is a system account with no login shell: it exists
# to own a process, not to be logged into.
listener_ensure_service_user() {
  local user=$1
  if listener_service_user_exists "${user}"; then
    echo "  service user:     ${user} already exists, skipped"
    return 0
  fi
  _useradd --system --create-home --shell /usr/sbin/nologin "${user}"
  echo "  service user:     created ${user}"
}

# --- engine access -----------------------------------------------------------

# True when the user is already a member of the group (primary or
# supplementary), so a re-run does not usermod again.
listener_user_in_group() {
  local user=$1 group=$2 g
  for g in $(_id -nG "${user}" 2>/dev/null); do
    [[ ${g} == "${group}" ]] && return 0
  done
  return 1
}

# Let the service user reach the container engine the provisioner will use.
#
# The listener runs as the service user and starts every job through the engine.
# Rootful docker exposes the daemon only on a socket owned by root:docker, so
# without the docker group the listener cannot run a single job -- and leaving
# that to a manual `usermod` contradicted the one-command deploy. The engine is
# picked the way runner_container_cli picks it: podman first (rootless, needs
# no group -- granting docker there would add root-equivalence for nothing),
# else docker. A docker group that does not exist is not invented: without it
# there is no rootful socket to grant (rootless docker, or no daemon yet).
# Never fatal: a missing engine is reported, and the job-time FAIL names it too.
listener_ensure_engine_access() {
  local user=$1
  if _have podman; then
    echo "  engine access:    podman (rootless); no docker group needed, skipped"
    return 0
  fi
  if ! _have docker; then
    echo "  engine access:    WARN no podman or docker on PATH; jobs cannot start until one is installed" >&2
    return 0
  fi
  if ! _getent group docker >/dev/null 2>&1; then
    echo "  engine access:    docker found but no docker group (not rootful docker?); ${user} needs its own engine socket, skipped"
    return 0
  fi
  if listener_user_in_group "${user}" docker; then
    echo "  engine access:    ${user} already in the docker group, skipped"
    return 0
  fi
  _usermod -aG docker "${user}"
  echo "  engine access:    added ${user} to the docker group (rootful docker)"
}

# --- the runner state tree ---------------------------------------------------

# The unit's private HOME lives inside RUNNER_HOME so SEC-3 can permit reaping.
listener_ensure_home() {
  local user=$1 home=$2
  if [[ -L ${home} ]]; then
    printf 'FAIL: listener HOME is a symbolic link: %s\n' "${home}" >&2
    return 1
  fi
  install -d -m 0700 "${home}"
  _chown "${user}:${user}" "${home}"
}

# systemd requires the writable directory to exist before starting the unit.
# Own the shared parent too so the service user can traverse it. Avoid
# recursive ownership changes because jobs and other types already live here.
listener_ensure_work_root() {
  local user=$1 parent="${LISTENER_PREFIX}/runners"
  install -d -m 0750 "${parent}" "${LISTENER_RUNNER_HOME}" "${LISTENER_WORK_ROOT}"
  _chown "${user}:${user}" "${parent}" "${LISTENER_RUNNER_HOME}" "${LISTENER_WORK_ROOT}"
  listener_ensure_home "${user}" "${LISTENER_HOME}"
  echo "  work root:        ${LISTENER_WORK_ROOT}, home ${LISTENER_HOME} (owned by ${user})"
}

# --- the environment file (the secret) --------------------------------------

# True when the environment file is present AND root-only (0600). A file that
# exists at a looser mode is a finding, not a step to skip: it holds a
# scale-set admin token.
listener_env_file_ready() {
  local file=$1
  [[ -f ${file} ]] || return 1
  [[ "$(stat -c '%a' "${file}" 2>/dev/null)" == 600 ]]
}

listener_secure_env_file() {
  local file=$1 mode
  mode=$(stat -c '%a' "${file}")
  if [[ ${mode} != 600 ]]; then
    printf 'WARNING: %s was mode %04d, not 0600. The token may have been exposed and should be rotated.\n' \
      "${file}" "${mode}" >&2
    chmod 0600 "${file}"
  fi
}

# Read a single-line value without executing the EnvironmentFile as shell code.
listener_env_value() {
  local file=$1 key=$2 value
  value=$(sed -nE "s/^[[:space:]]*${key}[[:space:]]*=[[:space:]]*(.*[^[:space:]])?[[:space:]]*$/\\1/p" "${file}" | tail -n 1)
  case ${value} in
    \"*\"|\'*\') value=${value:1:-1} ;;
  esac
  printf '%s\n' "${value}"
}

# A legacy env without RUNNER_TYPE can only select the sole type in its config.
listener_legacy_type() {
  local fallback_config=$1 type config
  type=$(listener_env_value "${LISTENER_LEGACY_ENV_FILE}" RUNNER_TYPE)
  if [[ -z ${type} ]]; then
    config=$(listener_env_value "${LISTENER_LEGACY_ENV_FILE}" RUNNER_TYPES_CONFIG)
    type=$(listener_config_name "${config:-${fallback_config}}" "" 2>/dev/null) || return 1
  fi
  printf '%s\n' "${type}"
}

# Emit defaults for absent or empty settings and relative script paths.
# An empty file yields the defaults for a new installation.
listener_missing_env_defaults() {
  local file=$1 config_url=$2 types_config=$3 type_name=$4
  local prefix=${LISTENER_PREFIX:-/opt/github-runner-listener}
  local owner="" assignment key value
  if [[ -z $(listener_env_value "${file}" SCALE_SET_OWNER) ]]; then
    if ! owner=$(hostname) || [[ -z ${owner} ]]; then
      echo "FAIL: cannot derive SCALE_SET_OWNER from hostname" >&2
      return 1
    fi
  fi
  for assignment in \
    "GITHUB_CONFIG_URL=${config_url}" \
    "RUNNER_TYPES_CONFIG=${types_config}" \
    "RUNNER_TYPE=${type_name}" \
    "RUNNER_MANAGED_BY=github-runner-listener-${type_name}" \
    "RUNNER_HOME=${prefix}/runners/${type_name}" \
    "SCALE_SET_OWNER=${owner}" \
    "PROVISION_SCRIPT=${prefix}/listener/provision-job.sh" \
    "REAP_SCRIPT=${prefix}/listener/reap.sh" \
    "HOST_PROBE_CMD=${prefix}/listener/host-probe.sh"; do
    key=${assignment%%=*}
    value=$(listener_env_value "${file}" "${key}")
    case ${key} in
      PROVISION_SCRIPT|REAP_SCRIPT|HOST_PROBE_CMD)
        [[ ${value} != /* ]] || continue ;;
      *)
        [[ -z ${value} ]] || continue ;;
    esac
    # An empty default cannot fill a setting on reruns.
    [[ -n ${assignment#*=} || ${file} == /dev/null ]] || continue
    printf '%s\n' "${assignment}"
  done
}

listener_backfill_env_file() {
  local file=$1 missing
  missing=$(listener_missing_env_defaults "$@") || return 1
  if [[ -n ${missing} ]]; then
    # The last assignment wins. The leading newline handles legacy files
    # without a final newline.
    printf '\n%s\n' "${missing}" >> "${file}" || return 1
    echo "  environment file: backfilled defaults in ${file} (0600)"
  else
    echo "  environment file: ${file} already in place (0600), skipped"
  fi
}

# Write the unit's EnvironmentFile, containing the token.
#
# The file is CREATED at 0600 and only then written to, so its contents never
# exist at a permissive mode -- a file created 0644 and chmodded afterwards is
# world-readable for the window in between, and a window is all a local attacker
# needs. Everything is written with shell redirection and the printf builtin, so
# the token is never an argument to an exec'd process.
listener_write_env_file() {
  local file=$1 config_url=$2 types_config=$3 type_name=$4 defaults
  if [[ -z ${LISTENER_TOKEN:-} ]]; then
    echo "FAIL: no token was provided; refusing to write ${file}" >&2
    return 1
  fi
  defaults=$(listener_missing_env_defaults /dev/null "${config_url}" "${types_config}" "${type_name}") || return 1
  install -d -m 0755 "$(dirname "${file}")" || return 1
  install -m 0600 /dev/null "${file}" || return 1
  {
    printf '# Written by script/deploy-listener.sh. Mode 0600, root-only.\n'
    printf '# The listener reads the token from this environment; it is never\n'
    printf '# passed on a command line and never logged.\n'
    printf 'GITHUB_TOKEN=%s\n' "${LISTENER_TOKEN}"
    printf '%s\n' "${defaults}"
  } >> "${file}" || return 1
  echo "  environment file: wrote ${file} (0600)"
}

# --- the systemd unit -------------------------------------------------------

# True when the installed unit exists and matches the desired unit, so an
# unchanged unit is not reinstalled and a DRIFTED one is not left in place.
listener_unit_current() {
  local src=$1 dst=$2
  [[ -f ${dst} ]] || return 1
  cmp -s "${src}" "${dst}"
}

listener_install_unit() {
  local src=$1 dst=$2
  install -d -m 0755 "$(dirname "${dst}")"
  install -m 0644 "${src}" "${dst}"
  _systemctl daemon-reload
  echo "  systemd unit:     installed ${dst}"
}

listener_deploy_template() (
  local src=$1 user=$2 rendered prefix etc replacing=0 active_units unit env_file type runner_home
  rendered=$(mktemp)
  trap 'rm -f -- "${rendered}"' EXIT

  # Escape sed replacement characters in the configured paths.
  prefix=$(printf '%s' "${LISTENER_PREFIX}" | sed 's/[\\&|]/\\&/g')
  etc=$(printf '%s' "${LISTENER_ETC}" | sed 's/[\\&|]/\\&/g')
  user=$(printf '%s' "${user}" | sed 's/[\\&|]/\\&/g')
  sed -e "s|^EnvironmentFile=/etc/github-runner-listener/|EnvironmentFile=${etc}/|" \
    -e "/^\(WorkingDirectory\|ExecStart\|ReadWritePaths\|Environment=HOME\)=/s|=/opt/github-runner-listener/|=${prefix}/|" \
    -e "s|^User=ci-runner$|User=${user}|" \
    -e "s|^Group=ci-runner$|Group=${user}|" "${src}" > "${rendered}"

  if listener_unit_current "${rendered}" "${LISTENER_UNIT_PATH}"; then
    echo "  systemd unit:     ${LISTENER_UNIT_PATH} already current, skipped"
  else
    if [[ -f ${LISTENER_UNIT_PATH} ]]; then
      replacing=1
      # The shared template also changes HOME for installed sibling instances.
      # Prepare their directories before installing it, including inactive units.
      for env_file in "${LISTENER_ETC}"/*.env; do
        [[ -f ${env_file} && ${env_file} != "${LISTENER_ENV_FILE}" ]] || continue
        type=${env_file##*/}
        type=${type%.env}
        listener_valid_type_name "${type}" || continue
        runner_home="${LISTENER_PREFIX}/runners/${type}"
        [[ -d ${runner_home} ]] || continue
        listener_ensure_home "${user}" "${runner_home}/home"
      done
    fi
    listener_install_unit "${rendered}" "${LISTENER_UNIT_PATH}"
    if (( replacing )); then
      active_units=$(_systemctl list-units --type=service --state=active --no-legend --plain --full --no-pager 'scaleset-listener@*.service')
      while read -r unit _; do
        [[ ${unit} == scaleset-listener@?*.service && ${unit} != "${LISTENER_UNIT_NAME}" ]] || continue
        _systemctl restart "${unit}"
        echo "  restarted:        ${unit} (shared template changed)"
      done <<< "${active_units}"
    fi
  fi
)

# listener_deploy_gc <deploy-dir>: install the Docker GC service + daily timer
# (rendered for this prefix and config dir) and enable the timer on a FIRST
# install. A rerun respects an operator who turned it off with
# `systemctl disable --now scaleset-listener-gc.timer`: an installed timer that
# is disabled stays disabled, so the opt-out survives redeploys.
listener_deploy_gc() (
  local src=$1 rendered existed=0 prefix etc
  rendered=$(mktemp -d)
  trap 'rm -rf -- "${rendered}"' EXIT
  [[ -f ${LISTENER_GC_TIMER_PATH} ]] && existed=1

  prefix=$(printf '%s' "${LISTENER_PREFIX}" | sed 's/[\\&|]/\\&/g')
  etc=$(printf '%s' "${LISTENER_ETC}" | sed 's/[\\&|]/\\&/g')
  sed -e "s|^ExecStart=/opt/github-runner-listener/|ExecStart=${prefix}/|" \
    -e "/^ExecStart=/s| --etc /etc/github-runner-listener\$| --etc ${etc}|" \
    "${src}/${LISTENER_GC_SERVICE_NAME}" > "${rendered}/service"
  cp -- "${src}/${LISTENER_GC_TIMER_NAME}" "${rendered}/timer"

  if listener_unit_current "${rendered}/service" "${LISTENER_GC_SERVICE_PATH}"; then
    echo "  docker GC unit:   ${LISTENER_GC_SERVICE_PATH} already current, skipped"
  else
    listener_install_unit "${rendered}/service" "${LISTENER_GC_SERVICE_PATH}"
  fi
  if listener_unit_current "${rendered}/timer" "${LISTENER_GC_TIMER_PATH}"; then
    echo "  docker GC timer:  ${LISTENER_GC_TIMER_PATH} already current, skipped"
  else
    listener_install_unit "${rendered}/timer" "${LISTENER_GC_TIMER_PATH}"
  fi

  if (( existed )) && ! listener_unit_enabled "${LISTENER_GC_TIMER_NAME}"; then
    echo "  docker GC:        ${LISTENER_GC_TIMER_NAME} left disabled (sudo systemctl enable --now ${LISTENER_GC_TIMER_NAME} to turn it on)"
    return 0
  fi
  listener_enable_unit "${LISTENER_GC_TIMER_NAME}"
  if ! listener_unit_active "${LISTENER_GC_TIMER_NAME}"; then
    _systemctl start "${LISTENER_GC_TIMER_NAME}"
  fi
  echo "  docker GC:        ${LISTENER_GC_TIMER_NAME} runs daily; turn it off with: sudo systemctl disable --now ${LISTENER_GC_TIMER_NAME}"
)

# listener_remove_gc: stop + disable the Docker GC timer and remove both unit
# files. Returns 0 when it removed a file (so the caller reloads systemd), 1
# when nothing was installed.
listener_remove_gc() {
  local removed=1 path
  listener_stop_disable_unit "${LISTENER_GC_TIMER_NAME}"
  for path in "${LISTENER_GC_TIMER_PATH}" "${LISTENER_GC_SERVICE_PATH}"; do
    if [[ -e ${path} || -L ${path} ]]; then
      rm -- "${path}"
      echo "  removed unit:     ${path}"
      removed=0
    fi
  done
  return "${removed}"
}

listener_unit_enabled() { _systemctl is-enabled "$1" >/dev/null 2>&1; }
listener_unit_active()  { _systemctl is-active  "$1" >/dev/null 2>&1; }

# Retire the service before removing the files it needs to drain or restart.
listener_stop_unit() {
  local unit=$1
  if listener_unit_active "${unit}"; then
    _systemctl stop "${unit}"
    echo "  stopped:          ${unit}"
  fi
}

listener_disable_unit() {
  local unit=$1
  if listener_unit_enabled "${unit}"; then
    _systemctl disable "${unit}" >/dev/null
    echo "  disabled:         ${unit}"
  fi
}

listener_stop_disable_unit() {
  listener_stop_unit "$1"
  listener_disable_unit "$1"
}

listener_enable_unit() {
  local unit=$1
  if listener_unit_enabled "${unit}"; then
    echo "  enable:           ${unit} already enabled, skipped"
    return 0
  fi
  _systemctl enable "${unit}"
  echo "  enable:           enabled ${unit}"
}

# Start the unit, or RESTART it when it is already running.
#
# The restart is the point: a re-run that only 'start's an already-active unit
# leaves the process on the old binary and the old environment file, and the
# deploy would report success having changed nothing about what is running.
listener_start_unit() {
  local unit=$1
  if listener_unit_active "${unit}"; then
    _systemctl restart "${unit}"
    echo "  start:            restarted ${unit} (it was already running)"
    return 0
  fi
  _systemctl start "${unit}"
  echo "  start:            started ${unit}"
}

# --- verification -----------------------------------------------------------

# Confirm the listener actually came up: the unit is active, it connected to its
# scale set, and it is reporting capacity.
#
# "systemctl is-active" alone is not enough, and that is the whole reason this
# function exists. A listener that cannot find its scale set exits, systemd
# restarts it (Restart=always), and the unit sits there looking activating/
# active while nothing works. Requiring evidence from the journal that it
# CONNECTED turns that into a failed deploy instead of a green one.
#
# The journal is inspected, never echoed: it is the one place a token could
# plausibly surface, and the deploy's output gets pasted into issues.
listener_verify() {
  local unit=$1
  local tries=${2:-${LISTENER_VERIFY_TRIES:-15}}
  local interval=${LISTENER_VERIFY_INTERVAL:-2}
  local i out

  if ! listener_unit_active "${unit}"; then
    echo "  unit:             NOT active" >&2
    echo "FAIL: ${unit} is not active. Inspect: journalctl -u ${unit} -n 100" >&2
    return 1
  fi
  echo "  unit:             active"

  for (( i = 0; i < tries; i++ )); do
    out=$(_journalctl -u "${unit}" -n 200 --no-pager 2>/dev/null || true)
    if grep -q 'listener up' <<< "${out}"; then
      echo "  scale set:        connected"
      if grep -qE 'capacity_report|capacity report' <<< "${out}"; then
        echo "  capacity:         reporting"
      else
        echo "  capacity:         not reported yet (the first snapshot is on an interval)"
      fi
      return 0
    fi
    (( i + 1 < tries )) && sleep "${interval}"
  done

  echo "FAIL: ${unit} is running but never reported connecting to a scale set." >&2
  echo "      Inspect: journalctl -u ${unit} -n 100" >&2
  return 1
}

# --- the runner-type config -------------------------------------------------

# Mode 1 / mode 2, in one line. Given labels are used verbatim (mode 2); no
# labels means exactly the scale set name (mode 1), so name and routing key
# coincide and a workflow writes `runs-on: <name>`.
#
# The default is resolved HERE and written down, rather than being left to an
# implicit fallback further down the stack. The scale-set client fills labels
# from the name only when the field arrives empty, and relying on that is what
# leaves the routing key recorded nowhere.
# Name what a config URL binds to, for the deploy plan's "Target:" line.
#
# This mirrors the scale-set client's own rule, which is purely about how many
# path segments the URL has: one is an organisation, two is a repository, and
# `enterprises/<name>` is the exception that is also two. Keeping the wording
# here in step with that parser is what lets the preview say WHERE a scale set
# will land -- and that matters most for a repository target, where naming the
# wrong one is an easy and consequential slip.
#
# It describes, it does not validate: an unexpected shape is reported as unknown
# and left for the client to reject, rather than second-guessed here.
listener_config_url_scope() {
  local path parts
  path=${1#*://}        # strip scheme
  path=${path#*/}       # strip host
  path=${path%/}        # strip a trailing slash
  [[ ${path} == "${1#*://}" ]] && path=""   # no path at all
  IFS='/' read -r -a parts <<<"${path}"
  case ${#parts[@]} in
    1) [[ -n ${parts[0]} ]] && printf 'organisation\n' || printf 'unknown scope\n' ;;
    2) if [[ ${parts[0],,} == enterprises ]]; then
         printf 'enterprise\n'
       else
         printf 'repository\n'
       fi ;;
    *) printf 'unknown scope\n' ;;
  esac
}

listener_default_labels() {
  local labels=$1 scale_set=$2
  printf '%s\n' "${labels:-${scale_set}}"
}

# Ask the Go command what the config says about a runner type. See the header:
# bash does not parse this file.
#
# TWO FAULTS, KEPT APART. "The tool could not be run" and "the tool ran and
# rejected the config" have different fixes -- build the tool, versus go and fix
# the YAML -- so they are reported differently: the first names the missing tool
# and returns LISTENER_ADMIN_NOT_FOUND, the second passes the tool's own status
# and its own diagnostic through untouched. They used to collapse into one
# message that blamed the config file whatever had actually happened.
listener_show_type() {
  local config=$1 type_name=$2 out rc=0
  if [[ -n ${type_name} ]]; then
    out=$(_scaleset_admin show --config "${config}" --type "${type_name}") || rc=$?
  else
    out=$(_scaleset_admin show --config "${config}") || rc=$?
  fi
  if (( rc != 0 )); then
    (( rc == LISTENER_ADMIN_NOT_FOUND )) && listener_admin_missing_msg >&2
    return "${rc}"
  fi
  printf '%s\n' "${out}"
}

# One field out of that report.
#
# The report is captured before it is filtered, so the failure that matters
# survives: piping the command straight into sed would hand the caller SED's
# exit status, and every failure of the tool -- missing or merely unhappy --
# would arrive as success.
listener_show_field() {
  local config=$1 type_name=$2 key=$3 out
  out=$(listener_show_type "${config}" "${type_name}") || return $?
  printf '%s\n' "${out}" | sed -n "s/^${key}=//p" | head -1
}

listener_config_name()    { listener_show_field "$1" "$2" name; }
listener_config_labels()  { listener_show_field "$1" "$2" labels; }
listener_config_scaleset(){ listener_show_field "$1" "$2" scale_set; }
listener_config_image()   { listener_show_field "$1" "$2" image; }
listener_runs_on_line()   { listener_show_field "$1" "$2" runs_on; }
# The type's EFFECTIVE runner group. An admin tool built before the field
# existed prints no runner_group line; that reads as empty, which the caller
# treats as Default -- the group such a tool always created in.
listener_config_runner_group() { listener_show_field "$1" "$2" runner_group; }

# Write a complete one-type runner-type config.
#
# This is GENERATION, not parsing: every value is one the caller already holds.
# It is how the interaction records what it settled on, so the config stays the
# single source of truth for routing instead of the answers living only in the
# operator's terminal scrollback.
#
# The optional sixth argument is the runner group. It is written down for the
# same reason the labels are: the listener resolves its scale set in the
# CONFIG's group, so a group that only reached the create would leave the
# listener looking in Default -- which, in the high-availability layout (one
# same-named scale set per host group), is another host's set or none at all.
listener_write_type_config() {
  local file=$1 name=$2 scale_set=$3 labels_csv=$4 image=$5 runner_group=${6-}
  local labels_yaml
  # [a, b, c] -- the flow-sequence form the sample uses.
  labels_yaml="[${labels_csv//,/, }]"
  install -d -m 0755 "$(dirname "${file}")"
  {
    printf '# Runner-type configuration for the scale-set listener.\n'
    printf '# Written by script/deploy-listener.sh.\n'
    printf '#\n'
    printf '# labels is THE ROUTING KEY: a workflow runs-on is matched against the\n'
    printf '# scale set LABELS. scale_set only NAMES the scale set.\n'
    printf 'runner_types:\n'
    printf '  - name: %s\n' "${name}"
    printf '    scale_set: %s\n' "${scale_set}"
    if [[ -n ${runner_group} ]]; then
      printf '    runner_group: %s\n' "${runner_group}"
    fi
    printf '    labels: %s\n' "${labels_yaml}"
    printf '    image: %s\n' "${image}"
  } > "${file}"
}
