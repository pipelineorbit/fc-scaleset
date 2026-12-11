#!/usr/bin/env bash
# Downloads a release of fc-scaleset, checks that this repository's release
# workflow built it from the release's tag, and unpacks it into
# ./fc-scaleset-VERSION. It installs nothing and doesn't need root: run
# host/install.sh from that folder afterwards.
#
#   get.sh [VERSION]    the latest release if no version is given
#
# It needs curl, tar and sha256sum. It checks the release with gh when gh is
# new enough and signed in. Otherwise, on Linux x86_64, it downloads the
# cosign release pinned below and checks that download against its SHA-256
# first; elsewhere it uses an installed cosign.
set -Eeuo pipefail
shopt -s inherit_errexit

repo=pipelineorbit/fc-scaleset
workflow=$repo/.github/workflows/release.yml
# The same as COSIGN_VERSION and COSIGN_SHA256 in versions.env, which a test
# checks. The SHA-256 is of cosign-linux-amd64.
cosign_version=3.1.6
cosign_sha256=318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6
# Older gh matched --signer-workflow as a regular expression (fixed in
# 2.97.0) and --source-ref without case (fixed in 2.102.0).
gh_minor=102

die() { echo "get.sh: $*" >&2; exit 1; }
[[ $# -le 1 && ${1:-} != -* ]] || die "usage: get.sh [VERSION]"
for tool in curl tar sha256sum; do
  command -v "$tool" >/dev/null || die "needs $tool"
done

version=${1:-}
if [[ -z $version ]]; then
  # GitHub redirects the latest release to its tag's page.
  latest=$(curl -fsS -o /dev/null -w '%{redirect_url}' "https://github.com/$repo/releases/latest") ||
    die "couldn't find the latest release"
  [[ $latest == */releases/tag/* ]] || die "couldn't find the latest release"
  version=${latest##*/}
fi
[[ $version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]] ||
  die "$version isn't a release version, such as v0.1.0"
dir=fc-scaleset-$version
archive=$dir-linux-amd64.tar.gz
[[ ! -e $dir ]] || die "$dir already exists"

# Here rather than in /tmp, which may not allow running cosign.
tmp=$(mktemp -d "$PWD/.get-fc-scaleset.XXXXXXXX")
trap 'rm -rf "$tmp"' EXIT
base=https://github.com/$repo/releases/download/$version
fetch() { # url file
  curl -fsSL --retry 3 -o "$2" "$1" || die "couldn't download $1"
}
echo "Downloading $archive"
fetch "$base/$archive" "$tmp/$archive"

# ghReady succeeds if gh can make the check: new enough, and signed in to
# github.com, not only to another host such as GitHub Enterprise Server.
ghReady() {
  local line
  command -v gh >/dev/null || return 1
  read -r line < <(gh --version 2>/dev/null) || return 1
  [[ $line =~ ^gh\ version\ ([0-9]+)\.([0-9]+)\. ]] || return 1
  ((BASH_REMATCH[1] > 2 || (BASH_REMATCH[1] == 2 && BASH_REMATCH[2] >= gh_minor))) || return 1
  GH_HOST=github.com gh auth status --hostname github.com >/dev/null 2>&1
}
# rejected says what the check printed, then stops.
rejected() { # checker output
  printf '%s\n' "$2" >&2
  die "$1 rejected $archive: it wasn't built by $workflow from $version. Don't use it."
}

if ghReady; then
  # The attestation comes from GitHub's API for this repository, not from
  # the release, so it can't be swapped along with the archive.
  out=$(GH_HOST=github.com gh attestation verify "$tmp/$archive" --repo "$repo" --signer-workflow "$workflow" \
    --source-ref "refs/tags/$version" --deny-self-hosted-runners 2>&1) || rejected gh "$out"
  checker=gh
else
  if [[ $(uname -s) == Linux && $(uname -m) == x86_64 ]]; then
    echo "Downloading cosign v$cosign_version to check it"
    fetch "https://github.com/sigstore/cosign/releases/download/v$cosign_version/cosign-linux-amd64" "$tmp/cosign"
    echo "$cosign_sha256  $tmp/cosign" | sha256sum -c --status - ||
      die "the cosign download doesn't match its pinned SHA-256"
    chmod 0755 "$tmp/cosign"
    cosign=$tmp/cosign
  else
    cosign=$(command -v cosign) ||
      die "can't check the download here: install cosign, or gh 2.$gh_minor.0 or newer and sign in"
  fi
  bundle=$dir.sigstore.json
  fetch "$base/$bundle" "$tmp/$bundle"
  out=$("$cosign" verify-blob-attestation --bundle "$tmp/$bundle" --new-bundle-format --type slsaprovenance1 \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-identity "https://github.com/$workflow@refs/tags/$version" \
    "$tmp/$archive" 2>&1) || rejected cosign "$out"
  checker=cosign
fi
echo "Checked with $checker: built by $workflow from $version."

tar -xzf "$tmp/$archive"
[[ -x $dir/fc-scaleset && -x $dir/host/install.sh ]] || die "$archive doesn't hold the files a release has"
echo "Unpacked $dir. Next: cd $dir && sudo host/install.sh all-in-one (or controller, or agent)."
