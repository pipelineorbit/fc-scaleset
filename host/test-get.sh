#!/usr/bin/env bash
# Tests get.sh without the network: curl, gh, cosign and uname are fakes,
# and PATH holds only them and the tools get.sh needs.
set -Eeuo pipefail
shopt -s inherit_errexit
here=$(cd "$(dirname "$0")" && pwd)
fail() { echo "test-get.sh: $*" >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
fakeBash=$(command -v bash)

# A release and a cosign release, as the fake curl serves them.
served=$tmp/served
mkdir -p "$served" "$tmp/pkg/fc-scaleset-v0.2.0/host"
printf '#!/bin/sh\n' >"$tmp/pkg/fc-scaleset-v0.2.0/fc-scaleset"
printf '#!/bin/sh\n' >"$tmp/pkg/fc-scaleset-v0.2.0/host/install.sh"
chmod 0755 "$tmp/pkg/fc-scaleset-v0.2.0/fc-scaleset" "$tmp/pkg/fc-scaleset-v0.2.0/host/install.sh"
tar -czf "$served/fc-scaleset-v0.2.0-linux-amd64.tar.gz" -C "$tmp/pkg" fc-scaleset-v0.2.0
echo '{}' >"$served/fc-scaleset-v0.2.0.sigstore.json"
# A checker: logs its arguments, and fails when FAKE_REJECT names it.
checker() { # name
  # shellcheck disable=SC2016 # expanded by the fake, not here
  printf '#!%s\necho "$*" >>%q/%s.log\n[[ ${FAKE_REJECT:-} != %s ]] || { echo "%s says no"; exit 1; }\n' \
    "$fakeBash" "$tmp" "$1" "$1" "$1"
}
checker pinned-cosign >"$served/cosign-linux-amd64"

# get.sh with the pinned cosign's SHA-256 set to the fake's, as a copy.
sum=$(sha256sum "$served/cosign-linux-amd64")
sed "s/^cosign_sha256=.*/cosign_sha256=${sum%% *}/" "$here/get.sh" >"$tmp/get.sh"
sed "s/^cosign_sha256=.*/cosign_sha256=$(printf '0%.0s' {1..64})/" "$here/get.sh" >"$tmp/get-wrong-pin.sh"
grep -q "^cosign_sha256=${sum%% *}$" "$tmp/get.sh" || fail "couldn't set the pinned SHA-256"

bin=$tmp/bin
mkdir -p "$bin"
for tool in bash tar gzip mktemp rm cp sha256sum chmod; do
  ln -s "$(command -v "$tool")" "$bin/$tool"
done
cat >"$bin/curl" <<FAKE
#!$fakeBash
# -w prints the latest release's redirect; -o saves a served file.
out="" url=""
while ((\$#)); do
  case \$1 in
    -w) echo "https://github.com/pipelineorbit/fc-scaleset/releases/tag/v0.2.0"; exit 0 ;;
    -o) out=\$2; shift ;;
    -*) ;;
    *) url=\$1 ;;
  esac
  shift
done
echo "\$url" >>"$tmp/curl.log"
[[ -f $served/\${url##*/} ]] || exit 22
cp "$served/\${url##*/}" "\$out"
FAKE
cat >"$bin/uname" <<FAKE
#!$fakeBash
case \$1 in -s) echo "\${FAKE_OS:-Linux}" ;; -m) echo x86_64 ;; esac
FAKE
cat >"$bin/gh.off" <<FAKE
#!$fakeBash
case "\$1 \${2:-}" in
  "--version ") echo "gh version \${FAKE_GH_VERSION:-2.106.1} (2026-12-03)"; exit 0 ;;
  "auth status")
    # Signed in only to another host unless FAKE_GH_AUTH says otherwise.
    [[ \$* == *"--hostname github.com"* && \${GH_HOST:-} == github.com ]] || exit 1
    exit "\${FAKE_GH_AUTH:-0}" ;;
esac
[[ \${GH_HOST:-} == github.com ]] || { echo "not github.com"; exit 1; }
echo "\$*" >>$tmp/gh.log
[[ \${FAKE_REJECT:-} != gh ]] || { echo "gh says no"; exit 1; }
FAKE
checker cosign >"$bin/cosign.off"
chmod 0755 "$bin/curl" "$bin/uname" "$bin/gh.off" "$bin/cosign.off"

# use puts the named fakes on PATH; get runs get.sh in a fresh folder.
use() {
  rm -f "$bin/gh" "$bin/cosign" "$tmp"/*.log
  for fake in "$@"; do ln -s "$bin/$fake.off" "$bin/$fake"; done
}
get() {
  rm -rf "$tmp/work"
  mkdir "$tmp/work"
  (cd "$tmp/work" && PATH=$bin "$fakeBash" "${script:-$tmp/get.sh}" "$@")
}
unpacked() { [[ -x $tmp/work/fc-scaleset-v0.2.0/fc-scaleset ]]; }
# clean fails if get.sh left its temporary folder behind.
clean() { # case
  if [[ -n $(find "$tmp/work" -maxdepth 1 -name '.get-fc-scaleset.*') ]]; then
    fail "$1: left its temporary folder"
  fi
}
logged() { # log, text
  grep -qF -- "$2" "$tmp/$1.log" 2>/dev/null
}
workflowArgs="--signer-workflow pipelineorbit/fc-scaleset/.github/workflows/release.yml --source-ref refs/tags/v0.2.0 --deny-self-hosted-runners"
identity="--certificate-identity https://github.com/pipelineorbit/fc-scaleset/.github/workflows/release.yml@refs/tags/v0.2.0"

use gh
out=$(get) || fail "gh: $out"
unpacked || fail "gh: not unpacked"
clean "a checked release"
if ! { [[ $out == *"Checked with gh"* ]] && logged gh "$workflowArgs"; }; then fail "gh wasn't asked for the workflow and tag"; fi
! logged curl cosign-linux-amd64 || fail "downloaded cosign although gh could check"
if FAKE_REJECT=gh get >/dev/null 2>&1; then fail "gh rejected it, but it succeeded"; fi
! unpacked || fail "unpacked what gh rejected"
clean "a rejected release"

for state in FAKE_GH_VERSION=2.101.9 FAKE_GH_VERSION=1.999.0 FAKE_GH_AUTH=1; do
  use gh
  out=$(export "${state?}"; get v0.2.0) || fail "$state: $out"
  if ! { [[ $out == *"Checked with cosign"* ]] && logged pinned-cosign "$identity"; }; then
    fail "$state: didn't fall back to the pinned cosign"
  fi
  ! logged gh "attestation" || fail "$state: used a gh that can't make the check"
done

use
out=$(get v0.2.0) || fail "pinned cosign: $out"
if ! { unpacked && logged pinned-cosign "--type slsaprovenance1" && logged pinned-cosign "$identity"; }; then
  fail "pinned cosign wasn't used as documented"
fi
if FAKE_REJECT=pinned-cosign get v0.2.0 >/dev/null 2>&1; then fail "cosign rejected it, but it succeeded"; fi
! unpacked || fail "unpacked what cosign rejected"
clean "a release cosign rejected"
use
if script=$tmp/get-wrong-pin.sh get v0.2.0 >/dev/null 2>&1; then fail "ran a cosign that didn't match its pin"; fi
if unpacked || [[ -e $tmp/pinned-cosign.log ]]; then fail "used a cosign that didn't match its pin"; fi
clean "a cosign that didn't match its pin"

use cosign
out=$(FAKE_OS=Darwin get v0.2.0) || fail "installed cosign: $out"
if ! { unpacked && logged cosign "$identity"; }; then fail "didn't use the installed cosign off Linux"; fi
use
if FAKE_OS=Darwin get v0.2.0 >/dev/null 2>&1; then fail "succeeded with nothing to check with"; fi

use gh
if get v0.3.0 >/dev/null 2>&1; then fail "a missing release succeeded"; fi
for bad in v1 v0.2 0.2.0 "v0.2.0 extra" --help; do
  # shellcheck disable=SC2086 # split on purpose
  if get $bad >/dev/null 2>&1; then fail "accepted $bad"; fi
done
rm -rf "$tmp/work" && mkdir -p "$tmp/work/fc-scaleset-v0.2.0"
if (cd "$tmp/work" && PATH=$bin "$fakeBash" "$tmp/get.sh" v0.2.0 >/dev/null 2>&1); then fail "overwrote an existing folder"; fi
echo "get.sh checks before unpacking, with gh, the pinned cosign or an installed one, and refuses bad input."
