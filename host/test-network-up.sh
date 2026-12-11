#!/usr/bin/env bash
# Tests the guests' network isolation without touching this machine's own
# network: the host, the internet, a private network and three guests are
# network namespaces, and the guests' veth devices are named like
# fc-scaleset's tap devices.
#
# By default it tests network-up, with its default settings, whatever this
# machine's /etc/fc-scaleset/network.env says. With --agent, it tests the
# agent's rules instead (fc-scaleset agent network apply), which add an
# exception list, private DNS servers, the controller's addresses, and
# dropping guest packets to the host before address translation. Needs
# root, nftables, iproute2, ping, sysctl, timeout and unshare, and iptables
# with --agent.
#
#   sudo host/test-network-up.sh [network-up]
#   sudo host/test-network-up.sh --agent /path/to/fc-scaleset
set -Eeuo pipefail
shopt -s inherit_errexit

here=$(cd "$(dirname "$0")" && pwd)
agent=
if [[ ${1:-} == --agent ]]; then
  [[ -n ${2:-} ]] || {
    echo "test-network-up.sh: --agent needs the fc-scaleset binary" >&2
    exit 1
  }
  agent=$(realpath "$2")
else
  network_up=$(realpath "${1:-$here/network-up}")
fi
((EUID == 0)) || {
  echo "test-network-up.sh: run as root" >&2
  exit 1
}
for tool in nft ip ping sysctl timeout unshare; do
  command -v "$tool" >/dev/null || {
    echo "test-network-up.sh: $tool is missing (packages: nftables, iproute2, iputils-ping, procps, coreutils, util-linux)" >&2
    exit 1
  }
done

prefix=fcs-test-$$
host=$prefix-host
net=$prefix-net
lan=$prefix-lan
namespaces=()
tmp=$(mktemp -d)
cleanup() {
  local name
  for name in ${namespaces[@]+"${namespaces[@]}"}; do
    ip netns del "$name" 2>/dev/null || true
  done
  rm -rf "$tmp"
}
trap cleanup EXIT

add_netns() {
  ip netns add "$1"
  namespaces+=("$1")
  ip -n "$1" link set lo up
}
add_netns "$host"
add_netns "$net"
add_netns "$lan"
# As systemd sets it, loose: forged packets get past the kernel's own check,
# so only the rules under test can stop them.
ip netns exec "$host" sysctl -q -w net.ipv4.conf.all.rp_filter=2

# The internet. 198.51.100.2 answers pings, and every other address is there
# to count what reaches it.
ip -n "$host" link add up0 type veth peer name eth0 netns "$net"
ip -n "$host" addr add 198.51.100.1/24 dev up0
ip -n "$host" link set up0 up
ip -n "$host" route add default via 198.51.100.2
for address in 198.51.100.2/24 198.51.100.{10,11,12,13,14,15,20,21}/32; do
  ip -n "$net" addr add "$address" dev eth0
done
ip -n "$net" link set eth0 up
# Like the internet, take packets from any source address: reverse path
# filtering here would drop forged ones before they're counted.
ip netns exec "$net" sysctl -q -w net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.eth0.rp_filter=0

# A private network on a second interface, like a VLAN with a GitHub
# Enterprise Server and a resolver on it.
ip -n "$host" link add lan0 type veth peer name eth0 netns "$lan"
ip -n "$host" addr add 10.77.0.1/16 dev lan0
ip -n "$host" link set lan0 up
for address in 10.77.0.10/16 10.77.0.53/16 10.77.1.5/16 10.77.2.5/16 169.254.169.254/32; do
  ip -n "$lan" addr add "$address" dev eth0
done
ip -n "$lan" link set eth0 up
# Where a cloud's metadata service would be.
ip -n "$host" route add 169.254.169.254/32 dev lan0
ip netns exec "$lan" sysctl -q -w net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.eth0.rp_filter=0

# Docker's forward policy, which drops what its DOCKER-USER chain doesn't
# let through. The agent adds its exception there.
if [[ -n $agent ]]; then
  command -v iptables >/dev/null || {
    echo "test-network-up.sh: iptables is missing (package: iptables)" >&2
    exit 1
  }
  ip netns exec "$host" iptables -N DOCKER-USER
  ip netns exec "$host" iptables -A FORWARD -j DOCKER-USER
  ip netns exec "$host" iptables -P FORWARD DROP
fi

# A port the host forwards elsewhere, as Docker does for a published port.
ip netns exec "$host" nft -f - <<'EOF'
table ip published {
  chain prerouting {
    type nat hook prerouting priority dstnat; policy accept;
    tcp dport 8080 dnat to 198.51.100.15:80
  }
}
EOF

# guest <name> <tap> <host address> <guest address>, as fc-scaleset sets up
# a slot: the host end of the tap gets the first address of the /30.
guest() {
  add_netns "$prefix-$1"
  ip -n "$host" link add "$2" type veth peer name eth0 netns "$prefix-$1"
  ip -n "$host" addr add "$3/30" dev "$2"
  ip -n "$host" link set "$2" up
  ip -n "$prefix-$1" addr add "$4/30" dev eth0
  ip -n "$prefix-$1" link set eth0 up
  ip -n "$prefix-$1" route add default via "$3"
}
guest g0 fcs0 172.16.0.1 172.16.0.2
guest g1 fcs1 172.16.0.5 172.16.0.6
# Outside the guests' range, like a subnet the rules don't cover.
guest g2 fcs2 10.99.0.1 10.99.0.2
# The sources g0 forges: a public address, g1's, and an unused one in the
# guest range.
for address in 203.0.113.7 172.16.0.6 172.16.9.9; do
  ip -n "$prefix-g0" addr add "$address/32" dev eth0
done

if [[ -n $agent ]]; then
  # The uplink is found from the default route.
  cat >"$tmp/agent.yaml" <<'EOF'
controller: https://198.51.100.20:8443
name: test
network:
  subnet: 172.16.0.0/16
  controllerHosts: [198.51.100.21]
  dns: [10.77.0.53, 198.51.100.2]
  allow: [10.77.0.10:8443, 10.77.1.0/24]
EOF
  apply() { ip netns exec "$host" "$agent" agent network apply --config "$tmp/agent.yaml"; }
else
  # In a mount namespace of its own, where an empty directory hides this
  # machine's network.env, if it has one.
  apply() {
    # shellcheck disable=SC2016 # expanded by sh -c
    ip netns exec "$host" unshare --mount sh -c \
      'if [ -d /etc/fc-scaleset ]; then mount -t tmpfs tmpfs /etc/fc-scaleset; fi && exec "$0"' "$network_up"
  }
fi
apply
# Twice, as at every start.
apply >/dev/null

# Each witness counts what reaches one address, before anything else sees it.
witness() { # namespace, then counter definitions as "name match..."
  local ns=$1 counters='' rules='' name match spec
  shift
  for spec in "$@"; do
    name=${spec%% *}
    match=${spec#* }
    counters+="  counter $name {}"$'\n'
    rules+="    $match counter name $name"$'\n'
  done
  ip netns exec "$ns" nft -f - <<EOF
table inet witness {
$counters
  chain input {
    type filter hook input priority filter; policy accept;
$rules  }
}
EOF
}
witness "$net" \
  "forged_public ip daddr 198.51.100.10 icmp type echo-request" \
  "forged_guest ip daddr 198.51.100.11 icmp type echo-request" \
  "forged_unused ip daddr 198.51.100.12 icmp type echo-request" \
  "outside_range ip daddr 198.51.100.13 icmp type echo-request" \
  "smtp ip daddr 198.51.100.14 tcp dport 25" \
  "forwarded ip daddr 198.51.100.15" \
  "controller ip daddr 198.51.100.20" \
  "controller_host ip daddr 198.51.100.21" \
  "not_nated ip saddr != 198.51.100.1 icmp type echo-request"
witness "$lan" \
  "allowed_port ip daddr 10.77.0.10 tcp dport 8443" \
  "other_port ip daddr 10.77.0.10 tcp dport 22" \
  "allowed_prefix ip daddr 10.77.1.5 tcp dport 22" \
  "private ip daddr 10.77.2.5" \
  "dns ip daddr 10.77.0.53 udp dport 53" \
  "dns_other_port ip daddr 10.77.0.53 tcp dport 80" \
  "lan_not_nated ip saddr != 10.77.0.1" \
  "link_local ip daddr 169.254.169.254"
witness "$prefix-g1" "from_g0 ip saddr 172.16.0.2"

in_guest() { # guest, then a command
  local name=$1
  shift
  ip netns exec "$prefix-$name" "$@"
}
ping_from() { # guest, then ping's arguments
  local name=$1
  shift
  in_guest "$name" ping -n -q -c 2 -i 0.2 -W 1 "$@" >/dev/null 2>&1
}
# Sends a TCP SYN, or a UDP datagram, from g0; whether it arrives is up to
# the witnesses.
tcp_from_g0() { in_guest g0 timeout 2 bash -c "exec 3<>/dev/tcp/$1/$2" 2>/dev/null || true; }
udp_from_g0() { in_guest g0 timeout 2 bash -c "echo x >/dev/udp/$1/$2" 2>/dev/null || true; }
arrived() { # namespace counter
  ip netns exec "$1" nft list counter inet witness "$2" | awk '$1 == "packets" { print $2 }'
}
some() { if (($1 > 0)); then echo yes; else echo no; fi; }

failures=0
checks=0
check() { # description expected actual
  checks=$((checks + 1))
  if [[ $2 == "$3" ]]; then
    echo "ok    $1"
  else
    echo "FAIL  $1: expected $2, got $3"
    failures=$((failures + 1))
  fi
}
reaches() { if ping_from "$@"; then echo yes; else echo no; fi; }

check "g0 reaches the internet" yes "$(reaches g0 198.51.100.2)"
check "g1 reaches the internet" yes "$(reaches g1 198.51.100.2)"
check "g0 reaches the host's tap address" no "$(reaches g0 172.16.0.1)"
check "g0 reaches the host's uplink address" no "$(reaches g0 198.51.100.1)"
# g0 holds g1's address to forge it below: without it for now, a ping to g1
# leaves g0 instead of staying inside it.
ip -n "$prefix-g0" addr del 172.16.0.6/32 dev eth0
ping_from g0 172.16.0.6 || true
check "packets from g0 that reached g1" 0 "$(arrived "$prefix-g1" from_g0)"
ip -n "$prefix-g0" addr add 172.16.0.6/32 dev eth0
ping_from g0 -I 203.0.113.7 198.51.100.10 || true
ping_from g0 -I 172.16.0.6 198.51.100.11 || true
ping_from g0 -I 172.16.9.9 198.51.100.12 || true
ping_from g2 198.51.100.13 || true
check "packets from g0 with a public source address that arrived" 0 "$(arrived "$net" forged_public)"
check "packets from g0 with g1's address that arrived" 0 "$(arrived "$net" forged_guest)"
check "packets from g0 with an unused guest range address that arrived" 0 "$(arrived "$net" forged_unused)"
check "packets from a guest outside the guest range that arrived" 0 "$(arrived "$net" outside_range)"
check "pings that arrived without NAT" 0 "$(arrived "$net" not_nated)"
tcp_from_g0 198.51.100.14 25
check "SYNs to port 25 that arrived" 0 "$(arrived "$net" smtp)"
tcp_from_g0 10.77.2.5 22
check "packets to a private address that arrived" 0 "$(arrived "$lan" private)"

if [[ -n $agent ]]; then
  tcp_from_g0 172.16.0.1 8080
  check "SYNs to a port the host forwards that arrived" 0 "$(arrived "$net" forwarded)"
  tcp_from_g0 198.51.100.20 8443
  check "SYNs to the controller that arrived" 0 "$(arrived "$net" controller)"
  tcp_from_g0 198.51.100.21 8443
  check "SYNs to the controller's other host that arrived" 0 "$(arrived "$net" controller_host)"
  tcp_from_g0 10.77.0.10 8443
  check "an allowed address reached on its port" yes "$(some "$(arrived "$lan" allowed_port)")"
  tcp_from_g0 10.77.0.10 22
  check "SYNs to an allowed address on another port that arrived" 0 "$(arrived "$lan" other_port)"
  tcp_from_g0 10.77.1.5 22
  check "an allowed prefix reached on any port" yes "$(some "$(arrived "$lan" allowed_prefix)")"
  udp_from_g0 10.77.0.53 53
  check "a private DNS server reached on port 53" yes "$(some "$(arrived "$lan" dns)")"
  tcp_from_g0 10.77.0.53 80
  check "SYNs to a private DNS server on another port that arrived" 0 "$(arrived "$lan" dns_other_port)"
  check "packets to the private network that arrived without NAT" 0 "$(arrived "$lan" lan_not_nated)"

  # Exceptions for the guests' subnet and link-local, put straight into the
  # rules past the configuration's checks, still open neither: what's always
  # dropped comes first.
  ip netns exec "$host" "$agent" agent network print --config "$tmp/agent.yaml" |
    sed 's|^    # 3\. The exceptions.*$|&\n    iifname "fcs*" ip daddr 172.16.0.0/16 accept\n    iifname "fcs*" ip daddr 169.254.0.0/16 accept|' >"$tmp/forced.nft"
  grep -q '169.254.0.0/16 accept' "$tmp/forced.nft"
  ip netns exec "$host" nft -f "$tmp/forced.nft"
  ip -n "$prefix-g0" addr del 172.16.0.6/32 dev eth0
  ping_from g0 172.16.0.6 || true
  check "packets from g0 that reached g1, with the guests' subnet forced into the exceptions" 0 "$(arrived "$prefix-g1" from_g0)"
  tcp_from_g0 169.254.169.254 80
  check "SYNs to link-local that arrived, with it forced into the exceptions" 0 "$(arrived "$lan" link_local)"
fi

if ((failures > 0)); then
  echo "$failures of $checks checks failed"
  exit 1
fi
echo "all $checks checks passed"
