#!/usr/bin/env bash
# Downloads a release of fc-scaleset, checks that this repository's release
# workflow built it from the release's tag, and unpacks it into
# ./fc-scaleset-VERSION. It installs nothing and doesn't need root: run
# host/install.sh from that folder afterwards.
#
#   get.sh [VERSION]    the latest release if no version is given
#
# Needs curl and tar, and gh (signed in) or cosign to check the download.
set -Eeuo pipefail
shopt -s inherit_errexit

repo=pipelineorbit/fc-scaleset
workflow=$repo/.github/workflows/release.yml
die() { echo "get.sh: $*" >&2; exit 1; }
[[ $# -le 1 && ${1:-} != -* ]] || die "usage: get.sh [VERSION]"
for tool in curl tar; do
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

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
base=https://github.com/$repo/releases/download/$version
echo "Downloading $archive"
curl -fsSL --retry 3 -o "$tmp/$archive" "$base/$archive" || die "couldn't download $base/$archive"

if command -v gh >/dev/null; then
  # The attestation comes from GitHub's API for this repository, not from
  # the release, so it can't be swapped along with the archive.
  gh attestation verify "$tmp/$archive" --repo "$repo" --signer-workflow "$workflow" \
    --source-ref "refs/tags/$version" --deny-self-hosted-runners >/dev/null ||
    die "$archive wasn't built by $workflow from $version; don't use it"
  echo "Verified with gh: built by $workflow from $version."
elif command -v cosign >/dev/null; then
  bundle=$dir.sigstore.json
  curl -fsSL --retry 3 -o "$tmp/$bundle" "$base/$bundle" || die "couldn't download $base/$bundle"
  cosign verify-blob-attestation --bundle "$tmp/$bundle" --new-bundle-format --type slsaprovenance1 \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-identity "https://github.com/$workflow@refs/tags/$version" \
    "$tmp/$archive" >/dev/null 2>&1 ||
    die "$archive wasn't built by $workflow from $version; don't use it"
  echo "Verified with cosign: built by $workflow from $version."
else
  die "install gh or cosign to check the download, or check it on another machine"
fi

tar -xzf "$tmp/$archive"
[[ -x $dir/fc-scaleset && -x $dir/host/install.sh ]] || die "$archive doesn't hold the files a release has"
echo "Unpacked $dir. Next: cd $dir && sudo host/install.sh all-in-one (or controller, or agent)."
