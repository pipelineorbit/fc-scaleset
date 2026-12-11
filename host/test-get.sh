#!/usr/bin/env bash
# Tests get.sh without the network: curl, gh and cosign are fakes, and PATH
# holds only them and the tools get.sh needs.
set -Eeuo pipefail
shopt -s inherit_errexit
here=$(cd "$(dirname "$0")" && pwd)
fail() { echo "test-get.sh: $*" >&2; exit 1; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# A release, as the fake curl serves it.
release=$tmp/release
mkdir -p "$release" "$tmp/pkg/fc-scaleset-v0.2.0/host"
printf '#!/bin/sh\n' >"$tmp/pkg/fc-scaleset-v0.2.0/fc-scaleset"
printf '#!/bin/sh\n' >"$tmp/pkg/fc-scaleset-v0.2.0/host/install.sh"
chmod 0755 "$tmp/pkg/fc-scaleset-v0.2.0/fc-scaleset" "$tmp/pkg/fc-scaleset-v0.2.0/host/install.sh"
tar -czf "$release/fc-scaleset-v0.2.0-linux-amd64.tar.gz" -C "$tmp/pkg" fc-scaleset-v0.2.0
echo '{}' >"$release/fc-scaleset-v0.2.0.sigstore.json"

bin=$tmp/bin
mkdir -p "$bin"
for tool in bash tar gzip mktemp rm cp; do
  ln -s "$(command -v "$tool")" "$bin/$tool"
done
cat >"$bin/curl" <<FAKE
#!$(command -v bash)
# -w prints the latest release's redirect; -o saves a file of the release.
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
[[ -f $release/\${url##*/} ]] || exit 22
cp "$release/\${url##*/}" "\$out"
FAKE
for fake in gh cosign; do
  cat >"$bin/$fake.off" <<FAKE
#!$(command -v bash)
echo "\$*" >>"$tmp/$fake.log"
exit "\${FAKE_RESULT:-0}"
FAKE
  chmod 0755 "$bin/$fake.off"
done
chmod 0755 "$bin/curl"
use() { # the verifiers on PATH
  rm -f "$bin/gh" "$bin/cosign" "$tmp"/*.log
  for v in "$@"; do ln -s "$bin/$v.off" "$bin/$v"; done
}
get() { # runs get.sh in a fresh directory
  rm -rf "$tmp/work"
  mkdir "$tmp/work"
  (cd "$tmp/work" && PATH=$bin "$here/get.sh" "$@")
}

use gh
get >/dev/null || fail "the latest release with gh"
[[ -x $tmp/work/fc-scaleset-v0.2.0/fc-scaleset ]] || fail "not unpacked"
grep -q -- "--signer-workflow pipelineorbit/fc-scaleset/.github/workflows/release.yml --source-ref refs/tags/v0.2.0 --deny-self-hosted-runners" "$tmp/gh.log" ||
  fail "gh wasn't asked for the workflow and tag: $(cat "$tmp/gh.log")"

if FAKE_RESULT=1 get v0.2.0 >/dev/null 2>&1; then fail "a rejected attestation succeeded"; fi
[[ ! -e $tmp/work/fc-scaleset-v0.2.0 ]] || fail "unpacked after a rejected attestation"

use cosign
get v0.2.0 >/dev/null || fail "cosign"
grep -q -- "--certificate-identity https://github.com/pipelineorbit/fc-scaleset/.github/workflows/release.yml@refs/tags/v0.2.0" "$tmp/cosign.log" ||
  fail "cosign wasn't asked for the workflow and tag: $(cat "$tmp/cosign.log")"
if FAKE_RESULT=1 get v0.2.0 >/dev/null 2>&1; then fail "a rejected cosign check succeeded"; fi
[[ ! -e $tmp/work/fc-scaleset-v0.2.0 ]] || fail "unpacked after a rejected cosign check"

use
if get v0.2.0 >/dev/null 2>&1; then fail "succeeded without gh or cosign"; fi
use gh
if get v0.3.0 >/dev/null 2>&1; then fail "a missing release succeeded"; fi
for bad in v1 v0.2 0.2.0 "v0.2.0 extra" --help; do
  # shellcheck disable=SC2086 # split on purpose
  if get $bad >/dev/null 2>&1; then fail "accepted $bad"; fi
done
rm -rf "$tmp/work" && mkdir -p "$tmp/work/fc-scaleset-v0.2.0"
if (cd "$tmp/work" && PATH=$bin "$here/get.sh" v0.2.0 >/dev/null 2>&1); then fail "overwrote an existing folder"; fi
echo "get.sh checks before unpacking, with gh or cosign, and refuses bad input."
