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
# An upgrade checks the configuration with the new binary first.
echo 'nonsense: 1' >>/etc/fc-scaleset/controller.yaml
rejectWith "controller.yaml doesn't validate with" "$here/install.sh" controller --binary "$binary" --no-start
sed -i '/^nonsense: 1$/d' /etc/fc-scaleset/controller.yaml
[[ $(sha256sum /etc/fc-scaleset/controller.yaml) == "$sum" ]] || fail "configuration not restored"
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

# Upgrades between releases, with wrappers that report a release version and
# run the binary under test otherwise. They live where the controller's user
# can run them.
work=$(mktemp -d /usr/local/libexec/fc-scaleset/.test.XXXXXXXX)
chmod 0755 "$work"
install -m 0755 "$binary" "$work/fc-scaleset"
release() { # version
  # shellcheck disable=SC2016 # $1 is the wrapper's own argument
  printf '#!/bin/sh\nif [ "$1" = --version ]; then echo "fc-scaleset version %s"; exit 0; fi\nexec %s "$@"\n' \
    "$1" "$work/fc-scaleset" >"$work/$1"
  chmod 0755 "$work/$1"
  echo "$work/$1"
}
"$here/install.sh" controller --binary "$(release v0.3.0)" --no-start
rejectWith "v0.2.0 is older than the installed v0.3.0" "$here/install.sh" controller --binary "$(release v0.2.0)" --no-start
out=$("$here/install.sh" controller --binary "$(release v0.5.0)" --no-start 2>&1)
[[ $out == *"agents still on v0.3 won't be able to connect to v0.5.0"* ]] || fail "no warning for a skipped minor version: $out"
"$here/install.sh" controller --binary "$(release v0.4.0)" --no-start --allow-downgrade >/dev/null
# Pre-releases go by SemVer precedence: rc.10 comes after rc.2.
"$here/install.sh" controller --binary "$(release v0.5.0-rc.2)" --no-start >/dev/null
"$here/install.sh" controller --binary "$(release v0.5.0-rc.10)" --no-start >/dev/null
rejectWith "v0.5.0-rc.9 is older than the installed v0.5.0-rc.10" \
  "$here/install.sh" controller --binary "$(release v0.5.0-rc.9)" --no-start
# A database a newer version migrated.
newer() { # SQL
  runuser -u fc-scaleset -- python3 -c 'import sqlite3, sys; c = sqlite3.connect(sys.argv[1]); c.execute(sys.argv[2]); c.commit(); c.close()' \
    /var/lib/fc-scaleset-controller/state.db "$1"
}
newer "INSERT INTO goose_db_version(version_id, is_applied) VALUES (999, 1)"
rejectWith "a newer version migrated the controller's database" "$here/install.sh" controller --binary "$binary" --no-start
out=$("$here/install.sh" controller --binary "$binary" --no-start --allow-downgrade 2>&1)
[[ $out == *"won't start with"*"until you restore the backup"* ]] || fail "no warning for a newer database: $out"
newer "DELETE FROM goose_db_version WHERE version_id = 999"
[[ -z $(find /var/lib/fc-scaleset-controller -maxdepth 1 ! -user fc-scaleset) ]] || fail "left files the controller's user doesn't own"
"$here/install.sh" controller --binary "$binary" --no-start >/dev/null
# A symlink where the installed binary goes is refused before it's run.
mv /usr/local/bin/fc-scaleset "$work/installed"
printf '#!/bin/sh\ntouch %s/ran\n' "$work" >"$work/elsewhere"
chmod 0755 "$work/elsewhere"
ln -s "$work/elsewhere" /usr/local/bin/fc-scaleset
rejectWith "refusing a symlink at /usr/local/bin/fc-scaleset" "$here/install.sh" controller --binary "$binary" --no-start
[[ ! -e $work/ran ]] || fail "ran the target of a symlinked binary"
rm /usr/local/bin/fc-scaleset
mv "$work/installed" /usr/local/bin/fc-scaleset
rm -rf "$work"
echo "Installer preserves state, refuses unsafe input and unsafe upgrades, and keeps seven scheduled backups."
