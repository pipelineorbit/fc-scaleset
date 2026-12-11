#!/usr/bin/env bash
# Runs a GitHub Actions job end to end through a controller and an agent on
# this machine: a real scale set on a test organization, the job dispatched
# in a test repository, and the runner in a microVM booted from the
# published image. CI runs it on a GitHub-hosted runner with KVM
# (.github/workflows/ci.yml). It changes the machine (users, systemd units,
# packages, firewall rules), so don't run it anywhere else.
#
#   sudo host/test-e2e.sh up     start the controller and an agent
#   sudo host/test-e2e.sh run    run a job on the scale set
#   sudo host/test-e2e.sh down   stop both, check nothing's left, and
#                                delete the scale set from GitHub
#
# Keep the variables below through sudo with --preserve-env=NAME,...
#
# up and down need E2E_ORG, E2E_APP_CLIENT_ID, E2E_APP_INSTALLATION_ID,
# E2E_APP_PRIVATE_KEY (the key itself, kept on tmpfs), SCALE_SET and, for
# up, IMAGE. run needs E2E_REPO, SCALE_SET and GH_TOKEN, a token that can
# dispatch workflows there. The repository has .github/workflows/fc-e2e.yml,
# which takes the label as its runs-on input and names its run after it.
set -Eeuo pipefail
shopt -s inherit_errexit

here=$(cd "$(dirname "$0")" && pwd)
secrets=/run/fcs-e2e
key=$secrets/app.pem
state=/mnt/fc-scaleset

fail() {
  echo "test-e2e.sh: $*" >&2
  exit 1
}

# waitFor runs a command every 2 seconds until it succeeds, or fails after
# the given number of seconds.
waitFor() {
  local seconds=$1 what=$2
  shift 2
  local end=$((SECONDS + seconds))
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < end)) || fail "timed out after ${seconds}s waiting for $what"
    sleep 2
  done
}

writeKey() {
  install -d -m 0700 -o fc-scaleset -g fc-scaleset "$secrets"
  (
    umask 077
    printf '%s\n' "$E2E_APP_PRIVATE_KEY" >"$key"
  )
  chown fc-scaleset:fc-scaleset "$key"
}

up() {
  : "${E2E_ORG:?}" "${E2E_APP_CLIENT_ID:?}" "${E2E_APP_INSTALLATION_ID:?}" "${E2E_APP_PRIVATE_KEY:?}" "${SCALE_SET:?}" "${IMAGE:?}"
  "$here/install.sh" all-in-one --binary /usr/local/bin/fc-scaleset --no-start
  # Without --controller, an all-in-one is private.
  grep -qx '  listen: "127.0.0.1:8443"' /etc/fc-scaleset/controller.yaml || fail "all-in-one doesn't listen on loopback"
  grep -qx '  url: "https://127.0.0.1:8443"' /etc/fc-scaleset/controller.yaml || fail "all-in-one's URL isn't loopback"
  # shellcheck source=../versions.env
  source "$here/../versions.env"
  writeKey

  install -d -m 0755 /etc/fc-scaleset
  cat >/etc/fc-scaleset/controller.yaml <<EOF
agents:
  listen: 127.0.0.1:8443
  url: https://127.0.0.1:8443
firecracker:
  version: $FIRECRACKER_VERSION
github:
  - name: e2e
    app:
      clientID: $E2E_APP_CLIENT_ID
      installationID: $E2E_APP_INSTALLATION_ID
      privateKeyFile: $key
scaleSets:
  - name: $SCALE_SET
    url: https://github.com/$E2E_ORG
    github: e2e
    maxRunners: 1
    vcpus: 2
    memoryMiB: 4096
    diskGiB: 20
    image: $IMAGE
EOF
  cat >/etc/fc-scaleset/agent.yaml <<EOF
controller: https://127.0.0.1:8443
name: ci
stateDir: $state
EOF
  "$here/install.sh" all-in-one --binary /usr/local/bin/fc-scaleset
  waitFor 60 "the agent to join" serverListed
  fc-scaleset ctl servers
}

serverListed() {
  fc-scaleset ctl servers --json | grep -q '"name":"ci"'
}

run() {
  : "${E2E_REPO:?}" "${SCALE_SET:?}" "${GH_TOKEN:?}"
  local id="" status conclusion
  # From the dispatch on, whatever ends this early, a failure or the job
  # being cancelled, cancels the run, so it doesn't wait for a runner
  # that's gone.
  unfinished=1
  trap cancelRun EXIT
  trap 'exit 1' INT TERM
  gh workflow run fc-e2e.yml -R "$E2E_REPO" -f runs-on="$SCALE_SET" >/dev/null
  local end=$((SECONDS + 120))
  while [[ -z $id ]]; do
    ((SECONDS < end)) || fail "the dispatched run didn't show up"
    sleep 5
    # A failed lookup is tried again.
    id=$(findRun) || true
  done
  dispatched=$id
  echo "Dispatched https://github.com/$E2E_REPO/actions/runs/$id"

  # Booting takes a minute or two; pulling the image the first time, longer.
  end=$((SECONDS + 20 * 60))
  local answer
  while :; do
    ((SECONDS < end)) || fail "the run didn't finish within 20 minutes"
    # A failed check is tried again.
    if answer=$(gh run view "$id" -R "$E2E_REPO" --json status,conclusion --jq '.status + " " + .conclusion'); then
      read -r status conclusion <<<"$answer"
      [[ $status == completed ]] && break
    fi
    sleep 10
  done
  unfinished=""
  [[ $conclusion == success ]] || fail "the run ended $conclusion"

  # It ran on one of this scale set's runners, in a microVM here.
  local runner
  runner=$(gh api "repos/$E2E_REPO/actions/runs/$id/jobs" --jq '.jobs[0].runner_name')
  [[ $runner == fc-* ]] || fail "the job ran on $runner, not on one of fc-scaleset's runners"
  # GitHub can say the run succeeded before the controller hears.
  waitFor 60 "the controller to see $runner's job complete" logged fc-scaleset-controller "a job completed" "runner=$runner" "result=succeeded"
  waitFor 10 "the agent's log of $runner listening" logged fc-scaleset-agent "runner listening" "runner=$runner"
  echo "The job ran on $runner and succeeded"
}

unfinished="" dispatched=""

# findRun prints the ID of the run dispatched at the scale set, which the
# test repository's workflow names after its label.
findRun() {
  gh run list -R "$E2E_REPO" -w fc-e2e.yml -e workflow_dispatch -L 30 --json databaseId,displayTitle \
    --jq ".[] | select(.displayTitle == \"fc-e2e on $SCALE_SET\") | .databaseId" | head -n 1
}

# cancelRun cancels the dispatched run if it didn't finish, finding it
# first if it hadn't been found.
cancelRun() {
  [[ -n $unfinished ]] || return 0
  local id=$dispatched try
  for try in 1 2 3 4 5; do
    [[ -z $id ]] || break
    ((try == 1)) || sleep 3
    id=$(findRun) || true
  done
  if [[ -n $id ]]; then
    echo "Cancelling run $id" >&2
    gh run cancel "$id" -R "$E2E_REPO" >/dev/null || true
  fi
}

# logged reports whether a unit logged a message with all the given
# attributes.
logged() {
  local unit=$1 msg=$2 lines
  shift 2
  lines=$(journalctl -u "$unit" --no-pager -o cat | grep -F "msg=\"$msg\"")
  for attr; do
    lines=$(grep -F "$attr" <<<"$lines")
  done
  [[ -n $lines ]]
}

down() {
  : "${E2E_ORG:?}" "${E2E_APP_CLIENT_ID:?}" "${E2E_APP_INSTALLATION_ID:?}" "${E2E_APP_PRIVATE_KEY:?}" "${SCALE_SET:?}"
  local problems=()
  # The agent stops its microVMs when it stops.
  systemctl stop fc-scaleset-agent || problems+=("the agent didn't stop cleanly")
  if pgrep -x firecracker >/dev/null; then
    problems+=("Firecracker processes are left: $(pgrep -x firecracker | tr '\n' ' ')")
  fi
  if ip -o link show | grep -qE '^[0-9]+: fcs'; then
    problems+=("tap devices are left: $(ip -o link show | grep -oE '^[0-9]+: fcs[^:@]*' | tr '\n' ' ')")
  fi
  local jails
  jails=$(find "$state/jail" -mindepth 2 -maxdepth 2 -printf '%f ' 2>/dev/null || true)
  [[ -z $jails ]] || problems+=("jails are left: $jails")
  # This disposable CI controller has one scale set. Let its stored identity
  # clean registrations before deleting the scale set through the admin API.
  # A controller that stopped early is started again for that cleanup.
  if ! systemctl is-active --quiet fc-scaleset-controller && systemctl start fc-scaleset-controller; then
    waitFor 60 "the controller" fc-scaleset ctl servers
  fi
  if systemctl is-active --quiet fc-scaleset-controller; then
    sed -i '/^scaleSets:/,$d' /etc/fc-scaleset/controller.yaml
    echo 'scaleSets: []' >>/etc/fc-scaleset/controller.yaml
    systemctl reload fc-scaleset-controller
    waitFor 180 "scale set cleanup" fc-scaleset ctl scaleset delete "$SCALE_SET"
  else
    problems+=("the controller isn't running, so scale set $SCALE_SET wasn't deleted from GitHub")
  fi
  systemctl stop fc-scaleset-controller || problems+=("the controller didn't stop cleanly")
  rm -rf "$secrets"

  if ((${#problems[@]} > 0)); then
    printf 'test-e2e.sh: %s\n' "${problems[@]}" >&2
    exit 1
  fi
  echo "Stopped cleanly, and deleted scale set $SCALE_SET"
}

case ${1:-} in
up | run | down) "$1" ;;
*)
  echo "usage: test-e2e.sh up|run|down" >&2
  exit 2
  ;;
esac
