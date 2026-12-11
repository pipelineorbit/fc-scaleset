package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/pipelineorbit/fc-scaleset/internal/agentapi"
	"github.com/pipelineorbit/fc-scaleset/internal/network"
)

// NetworkRules is what the guests' nftables table is made from.
type NetworkRules struct {
	// TapPrefix names the guests' tap devices: <prefix><slot>.
	TapPrefix string
	Uplink    string
	Subnet    netip.Prefix
	DNS       []netip.Addr
	Allow     []AllowEntry
	// Controller is the controller's addresses, which guests can't reach.
	Controller []netip.Addr
}

// blockedRanges is every private and special-purpose range: guests reach
// none of them, except through network.allow and private DNS servers.
var blockedRanges = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"224.0.0.0/4", "240.0.0.0/4",
}

// TableName is the agent's nftables table.
const TableName = "fc_scaleset"

// The order of the forward chain is the order in docs/design/03-agent.md:
// what's always dropped comes before the exceptions, so no exception can
// open it.
var rulesTemplate = template.Must(template.New("rules").Parse(`table inet {{.Table}}
delete table inet {{.Table}}
table inet {{.Table}} {
  set never {
    type ipv4_addr
    flags interval
    elements = { {{.Never}} }
  }
  set blocked {
    type ipv4_addr
    flags interval
    elements = { {{.Blocked}} }
  }
  set controller {
    type ipv4_addr
{{- if .Controller}}
    elements = { {{.Controller}} }
{{- end}}
  }

  # 1. Before address translation: a guest can only send from its own
  # address (strict reverse path filtering: the source must be routed
  # through the tap it came in on, which is only its guest's /30), never
  # from outside the guests' subnet, and never to the host itself, so a
  # port the host forwards elsewhere, as Docker's are, isn't reachable.
  chain prerouting {
    type filter hook prerouting priority raw; policy accept;
    iifname "{{.Tap}}" meta nfproto ipv6 drop
    iifname "{{.Tap}}" ip saddr != {{.Subnet}} drop
    iifname "{{.Tap}}" fib saddr . iif oif missing drop
    iifname "{{.Tap}}" fib daddr type local drop
  }

  chain input {
    type filter hook input priority filter - 1; policy accept;
    iifname "{{.Tap}}" drop
  }

  chain forward {
    type filter hook forward priority filter - 1; policy accept;
    # 2. Always dropped.
    iifname "{{.Tap}}" oifname "{{.Tap}}" drop
    iifname "{{.Tap}}" ip daddr @never drop
    iifname "{{.Tap}}" ip daddr @controller drop
    iifname "{{.Tap}}" tcp dport 25 drop
    # 3. The exceptions, out of any interface.
{{- range .Exceptions}}
    iifname "{{$.Tap}}" {{.}} accept
{{- end}}
    # 4. Every other private address, and anything not for the uplink.
    iifname "{{.Tap}}" ip daddr @blocked drop
    iifname "{{.Tap}}" oifname != "{{.Uplink}}" drop
    # 5. The internet.
    iifname "{{.Tap}}" accept
    oifname "{{.Tap}}" ct state established,related accept
    oifname "{{.Tap}}" drop
  }

  chain postrouting {
    type nat hook postrouting priority srcnat; policy accept;
    ip saddr {{.Subnet}} oifname != "{{.Tap}}" masquerade
  }
}
`))

// Render returns the nftables script that replaces the agent's table in one
// transaction.
func (r NetworkRules) Render() (string, error) {
	if err := validInterfaceName(r.Uplink); err != nil {
		return "", err
	}
	// The rules treat every interface named <tapPrefix>* as a guest's.
	if strings.HasPrefix(r.Uplink, r.TapPrefix) {
		return "", fmt.Errorf("the uplink %s starts with the tap prefix %q, so the rules would treat it as a guest's: set network.tapPrefix", r.Uplink, r.TapPrefix)
	}
	if !r.Subnet.IsValid() || !r.Subnet.Addr().Is4() {
		return "", errors.New("the guests' subnet isn't an IPv4 prefix")
	}
	never := append([]string{r.Subnet.String()}, prefixStrings(neverAllowed)...)
	var exceptions []string
	for _, e := range r.Allow {
		if e.Port == 0 {
			exceptions = append(exceptions, fmt.Sprintf("ip daddr %s", e.Prefix))
		} else {
			exceptions = append(exceptions, fmt.Sprintf("ip daddr %s meta l4proto { tcp, udp } th dport %d", e.Prefix, e.Port))
		}
	}
	for _, d := range r.DNS {
		if isBlocked(d) {
			exceptions = append(exceptions, fmt.Sprintf("ip daddr %s meta l4proto { tcp, udp } th dport 53", d))
		}
	}
	var controller []string
	for _, a := range r.Controller {
		if a.Is4() || a.Is4In6() {
			controller = append(controller, a.Unmap().String())
		}
	}
	slices.Sort(controller)
	controller = slices.Compact(controller)
	var b bytes.Buffer
	err := rulesTemplate.Execute(&b, map[string]any{
		"Table":      TableName,
		"Tap":        r.TapPrefix + "*",
		"Uplink":     r.Uplink,
		"Subnet":     r.Subnet.String(),
		"Never":      strings.Join(never, ", "),
		"Blocked":    strings.Join(blockedRanges, ", "),
		"Controller": strings.Join(controller, ", "),
		"Exceptions": exceptions,
	})
	return b.String(), err
}

func prefixStrings(ps []netip.Prefix) []string {
	s := make([]string, len(ps))
	for i, p := range ps {
		s[i] = p.String()
	}
	return s
}

func isBlocked(a netip.Addr) bool {
	for _, s := range blockedRanges {
		if netip.MustParsePrefix(s).Contains(a) {
			return true
		}
	}
	return false
}

// checkTapPrefix refuses a host interface whose name starts with the tap
// prefix: the rules would treat its traffic as a guest's, which could cut
// the host off. A guest's tap is named <prefix><slot>, and it's none of
// what sysfs (under sysClassNet) shows a host's interfaces to be: a NIC
// (device), a bond, a bridge, or a VLAN or macvlan on another interface
// (lower_*). A name alone isn't enough: eth0 matches the prefix eth.
func checkTapPrefix(prefix string, interfaces []string, sysClassNet string) error {
	for _, name := range interfaces {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		bad := !network.IsSlotTap(prefix, name)
		for _, mark := range []string{"device", "bonding", "bridge"} {
			if _, err := os.Stat(filepath.Join(sysClassNet, name, mark)); err == nil {
				bad = true
			}
		}
		if lower, _ := filepath.Glob(filepath.Join(sysClassNet, name, "lower_*")); len(lower) > 0 {
			bad = true
		}
		if bad {
			return fmt.Errorf("the interface %s starts with the tap prefix %q, so the rules would treat it as a guest's: set network.tapPrefix", name, prefix)
		}
	}
	return nil
}

// validInterfaceName accepts the names nftables and iptables rules can
// carry without quoting problems.
func validInterfaceName(name string) error {
	ok := name != "" && len(name) <= 15
	for _, c := range name {
		ok = ok && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-')
	}
	if !ok {
		return fmt.Errorf("%q isn't an interface name the network rules can use", name)
	}
	return nil
}

// DefaultRouteInterface reads the interface with the IPv4 default route
// from routes, in the format of /proc/net/route.
func DefaultRouteInterface(routes io.Reader) (string, error) {
	s := bufio.NewScanner(routes)
	for s.Scan() {
		f := strings.Fields(s.Text())
		// Iface Destination Gateway Flags RefCnt Use Metric Mask ...
		if len(f) >= 8 && f[1] == "00000000" && f[7] == "00000000" {
			return f[0], nil
		}
	}
	if err := s.Err(); err != nil {
		return "", err
	}
	return "", errors.New("there's no IPv4 default route; set network.uplink")
}

// Resolver looks up a name's addresses; *net.Resolver is one.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// NetworkRules works out the rules from the configuration, resolving the
// uplink and the controller's addresses.
func (c *Config) NetworkRules(ctx context.Context, resolver Resolver) (NetworkRules, error) {
	subnet, err := c.Subnet()
	if err != nil {
		return NetworkRules{}, err
	}
	dns, err := c.DNS()
	if err != nil {
		return NetworkRules{}, err
	}
	allow, err := c.Allow()
	if err != nil {
		return NetworkRules{}, err
	}
	uplink := c.Network.Uplink
	if uplink == "" {
		f, err := os.Open("/proc/net/route")
		if err != nil {
			return NetworkRules{}, fmt.Errorf("failed to find the uplink: %w", err)
		}
		uplink, err = DefaultRouteInterface(f)
		f.Close()
		if err != nil {
			return NetworkRules{}, err
		}
	}
	r := NetworkRules{TapPrefix: c.Network.TapPrefix, Uplink: uplink, Subnet: subnet, DNS: dns, Allow: allow}
	if c.Network.BlockController {
		if r.Controller, err = c.controllerAddrs(ctx, resolver); err != nil {
			return NetworkRules{}, err
		}
	}
	return r, nil
}

// controllerAddrs resolves the controller URL's host and
// network.controllerHosts. Any that fails fails them all, so guests are never
// let through to an address that couldn't be looked up.
func (c *Config) controllerAddrs(ctx context.Context, resolver Resolver) ([]netip.Addr, error) {
	u, err := agentapi.ParseControllerURL(c.Controller)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var addrs []netip.Addr
	seen := map[string]bool{}
	for _, host := range append([]string{u.Hostname()}, c.Network.ControllerHosts...) {
		if seen[host] {
			continue
		}
		seen[host] = true
		if a, err := netip.ParseAddr(host); err == nil {
			addrs = append(addrs, a.Unmap())
			continue
		}
		// Any family: guests only reach IPv4 addresses, and Render keeps
		// those, but a controller with only IPv6 ones is fine.
		found, err := resolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve the controller's addresses, which guests are kept from: %w", err)
		}
		addrs = append(addrs, found...)
	}
	return addrs, nil
}

// ApplyNetworkRules turns on IPv4 forwarding, replaces the agent's table,
// and lets guest traffic past Docker's forward rules when Docker is there.
func ApplyNetworkRules(ctx context.Context, r NetworkRules) error {
	script, err := r.Render()
	if err != nil {
		return err
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	names := make([]string, len(ifaces))
	for i, iface := range ifaces {
		names[i] = iface.Name
	}
	if err := checkTapPrefix(r.TapPrefix, names, "/sys/class/net"); err != nil {
		return err
	}
	// The rules first: if they fail, forwarding is never turned on without
	// them.
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("failed to apply the network rules: %w: %s", err, bytes.TrimSpace(out))
	}
	if err := os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0o644); err != nil {
		return fmt.Errorf("failed to turn on IPv4 forwarding: %w", err)
	}
	return allowPastDocker(ctx, r.TapPrefix)
}

// allowPastDocker adds the exceptions Docker's DOCKER-USER chain needs.
// Docker sets the iptables FORWARD policy to drop, which would drop guest
// traffic after the agent's own table accepted it. The agent's table
// already decides where guests may go, so the exception is for any
// interface.
func allowPastDocker(ctx context.Context, tapPrefix string) error {
	if _, err := exec.LookPath("iptables"); err != nil {
		return nil
	}
	if exec.CommandContext(ctx, "iptables", "-n", "-L", "DOCKER-USER").Run() != nil {
		return nil
	}
	tap := tapPrefix + "+"
	for _, rule := range [][]string{
		{"-i", tap, "-j", "ACCEPT"},
		{"-o", tap, "-m", "conntrack", "--ctstate", "RELATED,ESTABLISHED", "-j", "ACCEPT"},
	} {
		check := append([]string{"-C", "DOCKER-USER"}, rule...)
		if exec.CommandContext(ctx, "iptables", check...).Run() == nil {
			continue
		}
		insert := append([]string{"-I", "DOCKER-USER"}, rule...)
		if out, err := exec.CommandContext(ctx, "iptables", insert...).CombinedOutput(); err != nil {
			return fmt.Errorf("failed to let guest traffic past Docker's rules: %w: %s", err, bytes.TrimSpace(out))
		}
	}
	return nil
}
