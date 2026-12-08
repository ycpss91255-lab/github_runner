#!/usr/bin/env bats
# status.sh LISTENERS section (#207): scale-set listener state per host.
#
# status.sh is sourced (its main is guarded), then systemctl / docker / ssh are
# shadowed as functions so no real unit, container or host is touched. Each
# test points LISTENER_ETC at a temp dir holding the <type>.env files that mark
# which listener types are configured.

setup() {
  SCRIPT="${BATS_TEST_DIRNAME}/../../../script/status.sh"
  TMP=$(mktemp -d)
  export RUNNER_HOME="${TMP}/runners"      # missing: no legacy runners
  export LISTENER_ETC="${TMP}/etc"
  mkdir -p "${LISTENER_ETC}"
  unset STATUS_HOSTS_FILE
}

teardown() {
  rm -rf "${TMP}"
}

# Fake systemd: cpu is up, gpu is paused (inactive + disabled).
fake_units() {
  systemctl() {
    case "$1 $2" in
      "is-active scaleset-listener@cpu")  echo active ;;
      "is-enabled scaleset-listener@cpu") echo enabled ;;
      "is-active scaleset-listener@gpu")  echo inactive; return 3 ;;
      "is-enabled scaleset-listener@gpu") echo disabled; return 1 ;;
      *) return 4 ;;
    esac
  }
  docker() {
    case " $* " in
      *managed-by=github-runner-listener-cpu*) printf 'aaa\nbbb\n' ;;
      *) ;;
    esac
  }
}

@test "listener_probe lists each configured type with its unit state and job count" {
  touch "${LISTENER_ETC}/cpu.env" "${LISTENER_ETC}/gpu.env" "${LISTENER_ETC}/scaleset-listener.env"
  source "${SCRIPT}"
  fake_units
  run listener_probe
  [ "${status}" -eq 0 ]
  [ "${output}" = $'cpu\tactive\tenabled\t2\ngpu\tinactive\tdisabled\t0' ]
}

@test "listener_probe prints nothing when no listener type is configured" {
  source "${SCRIPT}"
  fake_units
  run listener_probe
  [ "${status}" -eq 0 ]
  [ -z "${output}" ]
}

@test "listener_state: active is up, stopped on purpose is paused, stopped but enabled is down" {
  source "${SCRIPT}"
  [ "$(listener_state active enabled)" = up ]
  [ "$(listener_state inactive disabled)" = paused ]
  [ "$(listener_state inactive masked)" = paused ]
  [ "$(listener_state inactive enabled)" = down ]
  [ "$(listener_state failed enabled)" = down ]
}

@test "collect_listener_rows with no host given reports this machine as local" {
  touch "${LISTENER_ETC}/cpu.env" "${LISTENER_ETC}/gpu.env"
  source "${SCRIPT}"
  fake_units
  ssh() { echo "ssh must not be called" >&2; return 99; }
  run collect_listener_rows
  [ "${status}" -eq 0 ]
  [ "${output}" = $'local\tcpu\tup\t2\nlocal\tgpu\tpaused\t0' ]
}

@test "collect_listener_rows probes a --host over ssh in batch mode and labels rows with it" {
  source "${SCRIPT}"
  CAP="${TMP}/ssh-args"
  ssh() { printf '%s\n' "$@" > "${CAP}"; cat >/dev/null; printf 'gpu\tactive\tenabled\t1\n'; }
  add_host_arg box-a
  run collect_listener_rows
  [ "${status}" -eq 0 ]
  [ "${output}" = $'box-a\tgpu\tup\t1' ]
  grep -qx 'BatchMode=yes' "${CAP}"
  grep -qx 'box-a' "${CAP}"
}

@test "collect_listener_rows marks a host it cannot reach as unreachable" {
  source "${SCRIPT}"
  ssh() { cat >/dev/null; return 255; }
  add_host_arg box-b
  run collect_listener_rows
  [ "${status}" -eq 0 ]
  [ "${output}" = $'box-b\t-\tunreachable\t-' ]
}

@test "collect_listener_rows reports a reachable host with no listener as none" {
  source "${SCRIPT}"
  ssh() { cat >/dev/null; return 0; }
  add_host_arg box-c
  run collect_listener_rows
  [ "${status}" -eq 0 ]
  [ "${output}" = $'box-c\t-\tnone\t-' ]
}

@test "a hosts file names each host and passes the rest of the line to ssh; comments are skipped" {
  cat > "${TMP}/hosts" <<'EOF'
# fleet
box-d -J jump-host user@box-d.internal

local
EOF
  touch "${LISTENER_ETC}/cpu.env"
  source "${SCRIPT}"
  fake_units
  CAP="${TMP}/ssh-args"
  ssh() { printf '%s\n' "$@" > "${CAP}"; cat >/dev/null; printf 'cpu\tinactive\tenabled\t0\n'; }
  load_hosts_file "${TMP}/hosts"
  run collect_listener_rows
  [ "${status}" -eq 0 ]
  [ "${output}" = $'box-d\tcpu\tdown\t0\nlocal\tcpu\tup\t2' ]
  [ "$(grep -n -x -e '-J' -e 'jump-host' -e 'user@box-d.internal' "${CAP}" | wc -l)" -eq 3 ]
}

@test "the table output carries a LISTENERS section after the runner table" {
  touch "${LISTENER_ETC}/cpu.env"
  source "${SCRIPT}"
  fake_units
  run main --no-color
  [ "${status}" -eq 0 ]
  [[ "${output}" == *"LISTENERS"* ]]
  printf '%s\n' "${output}" | grep -qE '^local +cpu +up +2$'
}

@test "--check fails when a listener is down or a host is unreachable, not when it is paused" {
  touch "${LISTENER_ETC}/gpu.env"
  source "${SCRIPT}"
  fake_units
  run main --check --no-color
  [ "${status}" -eq 0 ]

  ssh() { cat >/dev/null; return 255; }
  run main --check --no-color --host box-e
  [ "${status}" -eq 1 ]
  [[ "${output}" == *"1 listener(s) unhealthy"* ]]
}

@test "--host and --hosts-file are parsed; a missing hosts file is an error" {
  run "${SCRIPT}" --hosts-file "${TMP}/nope"
  [ "${status}" -ne 0 ]
  [[ "${output}" == *"hosts file not found"* ]]
  run "${SCRIPT}" --host
  [ "${status}" -ne 0 ]
}
