#!/usr/bin/env bash
# Install from a trusted checkout or unpacked release; never downloads a binary.
set -Eeuo pipefail
shopt -s inherit_errexit

here=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../versions.env
source "$here/../versions.env"
binary=$here/../fc-scaleset
role=${1:-}
controller="" token="" ca="" start=1
die() { echo "install.sh: $*" >&2; exit 1; }
usage() {
  echo "usage: host/install.sh all-in-one|controller|agent [--binary FILE] [--controller HTTPS_URL] [--join-token-file FILE] [--ca-file FILE] [--no-start]"
  echo "  all-in-one  the controller and an agent on this machine; --controller lets other servers join too"
  echo "  controller  the controller only, for agents elsewhere; a new one needs --controller"
  echo "  agent       an agent only; a new one needs --controller and --join-token-file"
  echo "Existing configuration and state are preserved. Active services are never restarted."
}
case "$role" in
  -h|--help) usage; exit 0 ;;
  all-in-one|controller|agent) shift ;;
  *) usage >&2; exit 2 ;;
esac
while (($#)); do
  case "$1" in
    --binary|--controller|--join-token-file|--ca-file)
      (($# >= 2)) && [[ -n $2 && $2 != --* ]] || die "$1 needs a value"
      case "$1" in
        --binary) binary=$2 ;;
        --controller) controller=$2 ;;
        --join-token-file) token=$2 ;;
        --ca-file) ca=$2 ;;
      esac
      shift 2 ;;
    --no-start) start=0; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown option (see --help)" ;;
  esac
done
[[ $role == agent || ( -z $token && -z $ca ) ]] || die "join-token-file and ca-file are only for agent"
origin='^https://([a-zA-Z0-9]([a-zA-Z0-9.-]*[a-zA-Z0-9])?|\[[0-9a-fA-F:]+\])(:[0-9]{1,5})?/?$'
[[ -z $controller || $controller =~ $origin ]] ||
  die "controller must be an HTTPS origin without credentials, a path, query or fragment"
if [[ $controller =~ :([0-9]+)/?$ ]]; then
  port=${BASH_REMATCH[1]}
  ((10#$port > 0 && 10#$port <= 65535)) || die "controller port must be between 1 and 65535"
fi
# Without --controller an all-in-one is already private; with it, others dial
# in, so a name or address only this machine can use is a mistake.
loopback='^https://(([a-z0-9-]+\.)*localhost|127\.[0-9.]+|0\.0\.0\.0|\[[0:]*(:0*1)?\]|\[[0:]*:ffff:7f[0-9a-f]{2}:[0-9a-f]{1,4}\])(:[0-9]+)?/?$'
if [[ $role == all-in-one && ${controller,,} =~ $loopback ]]; then
  die "all-in-one --controller takes the URL other servers dial, not one only this machine can use"
fi
((EUID == 0)) || die "run as root"
[[ $(uname -s) == Linux && $(uname -m) == x86_64 ]] || die "this installer supports x86_64 Linux"
[[ -d /run/systemd/system ]] || die "systemd must be running"
command -v apt-get >/dev/null || die "this installer needs apt-get (Debian or Ubuntu)"
[[ -f $binary && -x $binary && ! -L $binary ]] || die "build or unpack the binary first, then pass --binary FILE"
"$binary" --version

# Fail before changing packages, files or services.
if systemctl is-active --quiet fc-scaleset.service || systemctl is-enabled --quiet fc-scaleset.service; then
  die "stop and disable the old fc-scaleset.service first: https://pipelineorbit.github.io/fc-scaleset/guide/install#migrating-from-the-single-service"
fi
for path in /etc/fc-scaleset /usr/local/bin /usr/local/libexec /usr/local/libexec/fc-scaleset \
  /etc/systemd/system /var/lib/fc-scaleset-controller /var/lib/fc-scaleset \
  /usr/local/bin/fc-scaleset /etc/fc-scaleset/controller.yaml /etc/fc-scaleset/agent.yaml \
  /etc/fc-scaleset/join-token /etc/fc-scaleset/controller-ca.pem \
  /usr/local/libexec/fc-scaleset/backup \
  /etc/systemd/system/fc-scaleset-controller.service /etc/systemd/system/fc-scaleset-agent.service \
  /etc/systemd/system/fc-scaleset-backup.service /etc/systemd/system/fc-scaleset-backup.timer; do
  [[ ! -L $path ]] || die "refusing a symlink at $path"
done
if [[ $role == all-in-one && -e /etc/fc-scaleset/controller.yaml && ! -e /etc/fc-scaleset/agent.yaml ]]; then
  die "an existing controller-only install needs an explicit agent install with its URL and a join token"
fi
if [[ $role == all-in-one && -e /etc/fc-scaleset/agent.yaml && ! -e /etc/fc-scaleset/controller.yaml ]]; then
  die "an existing agent cannot be moved to a new controller by the installer"
fi
listen=:8443
if [[ $role != agent ]]; then
  if [[ ! -e /etc/fc-scaleset/controller.yaml ]]; then
    if [[ $role == all-in-one && -z $controller ]]; then
      controller=https://127.0.0.1:8443 listen=127.0.0.1:8443
    else
      [[ -n $controller ]] || die "a new controller needs --controller https://HOST:8443"
    fi
  elif [[ $role == all-in-one && -n $controller ]]; then
    die "controller.yaml already exists; to let other servers join, edit it instead: https://pipelineorbit.github.io/fc-scaleset/guide/install#opening-an-existing-all-in-one"
  elif [[ -n $controller ]]; then
    die "controller.yaml already exists; edit its URL there instead of passing --controller"
  fi
fi
if [[ $role != controller ]]; then
  [[ -c /dev/kvm && -r /dev/kvm && -w /dev/kvm ]] || die "/dev/kvm is missing or inaccessible; enable virtualization"
  [[ -f /sys/fs/cgroup/cgroup.controllers ]] || die "cgroup v2 is required"
  if [[ -e /etc/fc-scaleset/agent.yaml ]]; then
    [[ -z $controller && -z $token && -z $ca ]] ||
      die "agent.yaml already exists; edit it there instead of passing connection options"
    "$binary" agent paths --config /etc/fc-scaleset/agent.yaml >/dev/null ||
      die "agent.yaml doesn't validate with this binary; fix it, then rerun"
  elif [[ $role == agent ]]; then
    [[ -n $controller && -n $token ]] || die "a new agent needs --controller and --join-token-file"
    [[ -f $token && -s $token && ! -L $token ]] || die "join-token-file must be a nonempty regular file"
    [[ $(stat -c %a "$token") == 600 && $(stat -c %u "$token") == 0 ]] ||
      die "join-token-file must be root-owned with mode 0600"
    [[ -z $ca || ( -f $ca && ! -L $ca ) ]] || die "ca-file must be a regular file"
    [[ ! -e /etc/fc-scaleset/join-token && ! -e /etc/fc-scaleset/controller-ca.pem ]] ||
      die "join-token or controller-ca.pem already exists; finish or clean up that installation first"
  fi
fi

export DEBIAN_FRONTEND=noninteractive
apt-get update -q
packages=(ca-certificates)
[[ $role == controller ]] || packages+=(curl nftables e2fsprogs iproute2)
apt-get install -y -q --no-install-recommends "${packages[@]}"
install -d -m 0755 /etc/fc-scaleset /usr/local/bin /usr/local/libexec/fc-scaleset

if [[ $role != agent ]]; then
  id fc-scaleset >/dev/null 2>&1 ||
    useradd --system --home-dir /var/lib/fc-scaleset-controller --shell /usr/sbin/nologin fc-scaleset
  [[ $(id -u fc-scaleset) != 0 ]] || die "the controller user must not be root"
  # Never recursively chown existing state or backups.
  if [[ ! -e /var/lib/fc-scaleset-controller ]]; then
    install -d -m 0700 -o fc-scaleset -g fc-scaleset /var/lib/fc-scaleset-controller
  fi
  # Manual backups go here before any migration or timer has made it.
  if [[ ! -e /var/lib/fc-scaleset-controller/backups ]]; then
    install -d -m 0700 -o fc-scaleset -g fc-scaleset /var/lib/fc-scaleset-controller/backups
  fi
  if [[ ! -e /etc/fc-scaleset/controller.yaml ]]; then
    (
      umask 022
      sed -e "s|^  listen:.*|  listen: \"$listen\"|" \
        -e "s|^  url:.*|  url: \"$controller\"|" \
        -e "s|^  version:.*|  version: $FIRECRACKER_VERSION|" \
        "$here/controller.yaml.example" >/etc/fc-scaleset/controller.yaml
    )
  fi
  install -m 0644 "$here/fc-scaleset-controller.service" "$here/fc-scaleset-backup.service" \
    "$here/fc-scaleset-backup.timer" /etc/systemd/system/
  install -m 0755 "$here/backup" /usr/local/libexec/fc-scaleset/backup
fi
if [[ $role != controller ]]; then
  id fcs-image >/dev/null 2>&1 ||
    useradd --system --no-create-home --home-dir / --shell /usr/sbin/nologin fcs-image
  [[ $(id -u fcs-image) != 0 ]] || die "the image preparation user must not be root"
  install -d -m 0755 /var/lib/fc-scaleset
  if [[ ! -e /etc/fc-scaleset/agent.yaml ]]; then
    public=""
    if [[ $role == all-in-one ]]; then
      # Other servers dial the public name, if there is one. This agent
      # dials loopback, so it never depends on the route there, and keeps
      # guests from the public name as it would from the controller's URL.
      if [[ $listen == :8443 ]]; then
        public=${controller#https://} public=${public%/}
        if [[ $public == \[* ]]; then public=${public#\[} public=${public%%]*}; else public=${public%:*}; fi
      fi
      controller=https://127.0.0.1:8443
    fi
    (
      umask 022
      sed "s|^controller:.*|controller: \"$controller\"|" \
        "$here/agent.yaml.example" >/etc/fc-scaleset/agent.yaml
      if [[ -n $public ]]; then
        printf 'network:\n  controllerHosts: ["%s"]\n' "$public" >>/etc/fc-scaleset/agent.yaml
      fi
      if [[ -n $ca ]]; then
        echo "caFile: /etc/fc-scaleset/controller-ca.pem" >>/etc/fc-scaleset/agent.yaml
      fi
    )
    [[ -z $token ]] || install -m 0600 "$token" /etc/fc-scaleset/join-token
    [[ -z $ca ]] || install -m 0644 "$ca" /etc/fc-scaleset/controller-ca.pem
  fi
  install -m 0644 "$here/fc-scaleset-agent.service" /etc/systemd/system/
fi

# Rename rather than writing through a running executable.
tmp=$(mktemp /usr/local/bin/.fc-scaleset.XXXXXXXX)
trap 'rm -f "$tmp"' EXIT
install -m 0755 "$binary" "$tmp"
mv -fT "$tmp" /usr/local/bin/fc-scaleset
systemctl daemon-reload
if ((start)); then
  if [[ $role != agent ]]; then
    systemctl enable --now fc-scaleset-controller.service
    systemctl enable --now fc-scaleset-backup.timer
  fi
  if [[ $role == all-in-one ]]; then
    # A staged install may have changed these paths in agent.yaml.
    paths=$(/usr/local/bin/fc-scaleset agent paths --config /etc/fc-scaleset/agent.yaml) ||
      die "agent.yaml doesn't validate; fix it, then rerun"
    mapfile -t paths <<<"$paths"
    ((${#paths[@]} == 2)) && [[ ${paths[0]} == /* && ${paths[1]} == /* ]] ||
      die "unexpected agent paths from agent.yaml"
    identity=${paths[0]}/agent/identity.json joinToken=${paths[1]}
    [[ ! -L $joinToken ]] || die "refusing a symlink at $joinToken"
  fi
  if [[ $role == all-in-one && ! -e $identity && ! -e $joinToken ]]; then
    [[ -d $(dirname "$joinToken") ]] || die "the directory for $joinToken doesn't exist"
    end=$((SECONDS + 60))
    until /usr/local/bin/fc-scaleset ctl servers >/dev/null 2>&1; do
      ((SECONDS < end)) || die "controller admin socket not ready after 60s; inspect journalctl -u fc-scaleset-controller"
      sleep 1
    done
    # A join token is allowed on disk until the agent deletes it after joining.
    tmp=$(mktemp "$(dirname "$joinToken")/.join-token.XXXXXXXX")
    chmod 0600 "$tmp"
    /usr/local/bin/fc-scaleset ctl join-token create --ttl 10m --uses 1 >"$tmp"
    mv -T "$tmp" "$joinToken"
  fi
  [[ $role == controller ]] || systemctl enable --now fc-scaleset-agent.service
fi
echo "Installed $role. Existing configurations are preserved; active services were not restarted."
echo "Check: fc-scaleset ctl status (on the controller), and journalctl -u fc-scaleset-agent (on each agent)."
