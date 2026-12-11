#!/usr/bin/env bash
# Only on a disposable Linux CI runner: installs files, users and units.
set -Eeuo pipefail
shopt -s inherit_errexit
here=$(cd "$(dirname "$0")" && pwd)
binary=${1:?usage: test-install.sh /path/to/fc-scaleset}
fail() { echo "test-install.sh: $*" >&2; exit 1; }
reject() {
  if "$@" >/dev/null 2>&1; then
    fail "an unsafe install unexpectedly succeeded"
  fi
}
# rejectWith is reject for the reason in its first argument.
rejectWith() {
  local want=$1 out
  shift
  if out=$("$@" 2>&1); then
    fail "an unsafe install unexpectedly succeeded"
  fi
  [[ $out == *"$want"* ]] || fail "expected \"$want\", got: $out"
}
[[ ! -e /etc/fc-scaleset ]] || fail "requires a clean disposable machine"
"$here/install.sh" controller --binary "$binary" --controller https://127.0.0.1:8443 --no-start
[[ ! -e /var/lib/fc-scaleset-controller/state.db ]] || fail "--no-start created a database"
[[ $(stat -c '%U:%a' /var/lib/fc-scaleset-controller) == fc-scaleset:700 ]] || fail "state ownership/mode"
echo '# preserved by reinstallation' >>/etc/fc-scaleset/controller.yaml
sum=$(sha256sum /etc/fc-scaleset/controller.yaml)
"$here/install.sh" controller --binary "$binary" --no-start
[[ $(sha256sum /etc/fc-scaleset/controller.yaml) == "$sum" ]] || fail "configuration overwritten"
reject "$here/install.sh" controller --binary "$binary" --controller https://other.example
reject "$here/install.sh" agent --binary "$binary" --controller 'https://bad.example/"'
reject "$here/install.sh" all-in-one --binary "$binary" --join-token-file /missing
for url in https://127.0.0.1:8443 https://LOCALHOST:8443 'https://[0:0:0:0:0:0:0:1]:8443'; do
  rejectWith "not one only this machine can use" "$here/install.sh" all-in-one --binary "$binary" --controller "$url"
done
rejectWith "needs an explicit agent install" \
  "$here/install.sh" all-in-one --binary "$binary" --controller https://ctl.example.com:8443
ln -s /etc/fc-scaleset/controller.yaml /etc/fc-scaleset/agent.yaml
reject "$here/install.sh" all-in-one --binary "$binary"
rm /etc/fc-scaleset/agent.yaml

cat >/etc/systemd/system/fc-scaleset.service <<'EOF'
[Service]
ExecStart=/bin/sleep infinity
[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable fc-scaleset.service
reject "$here/install.sh" controller --binary "$binary"
systemctl disable fc-scaleset.service
rm /etc/systemd/system/fc-scaleset.service
systemctl daemon-reload

"$here/install.sh" controller --binary "$binary"
for ((i=0; i<60; i++)); do
  fc-scaleset ctl status >/dev/null 2>&1 && break
  sleep 1
done
fc-scaleset ctl status
[[ $(stat -c '%U:%a' /var/lib/fc-scaleset-controller/state.db) == fc-scaleset:600 ]] || fail "database ownership/mode"
[[ $(stat -c '%U:%a' /var/lib/fc-scaleset-controller/backups) == fc-scaleset:700 ]] || fail "backups ownership/mode"
# The host guide's manual backup works on a fresh install.
runuser -u fc-scaleset -- fc-scaleset controller backup \
  --state-dir /var/lib/fc-scaleset-controller /var/lib/fc-scaleset-controller/backups/manual.db
[[ $(stat -c '%U:%a' /var/lib/fc-scaleset-controller/backups/manual.db) == fc-scaleset:600 ]] || fail "manual backup ownership/mode"
runuser -u fc-scaleset -- touch /var/lib/fc-scaleset-controller/backups/manual-kept.db \
  /var/lib/fc-scaleset-controller/backups/before-migration-kept.db
for ((i=0; i<9; i++)); do
  # Nine quick starts exceed systemd's default start rate limit.
  systemctl reset-failed fc-scaleset-backup.service
  systemctl start fc-scaleset-backup.service
done
[[ $(find /var/lib/fc-scaleset-controller/backups -name 'daily-*.db' | wc -l) == 7 ]] ||
  fail "didn't retain exactly seven scheduled backups"
[[ -f /var/lib/fc-scaleset-controller/backups/manual-kept.db &&
  -f /var/lib/fc-scaleset-controller/backups/before-migration-kept.db ]] || fail "deleted nonscheduled backups"
# An upgrade installs but must not interrupt a running controller.
pid=$(systemctl show -p MainPID --value fc-scaleset-controller)
"$here/install.sh" controller --binary "$binary"
[[ $(systemctl show -p MainPID --value fc-scaleset-controller) == "$pid" ]] || fail "restarted a running controller"
systemctl stop fc-scaleset-backup.timer fc-scaleset-controller
echo "Installer preserves state, refuses unsafe input, and keeps seven scheduled backups."
