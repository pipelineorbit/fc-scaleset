package agent

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRules(t *testing.T) NetworkRules {
	t.Helper()
	c, err := ParseConfig([]byte(minimal + `
network:
  uplink: enp34s0
  dns: [10.0.0.2, 1.1.1.1]
  allow: [10.20.0.15:443, 10.30.0.0/24]
`))
	require.NoError(t, err)
	c.Controller = "https://203.0.113.9:8443"
	r, err := c.NetworkRules(context.Background(), net.DefaultResolver)
	require.NoError(t, err)
	return r
}

// line returns where the rule containing s is, failing if there isn't one.
func line(t *testing.T, script, s string) int {
	t.Helper()
	for i, l := range strings.Split(script, "\n") {
		if strings.Contains(l, s) {
			return i
		}
	}
	t.Fatalf("no rule with %q in:\n%s", s, script)
	return -1
}

func TestNetworkRules(t *testing.T) {
	r := testRules(t)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("203.0.113.9")}, r.Controller)
	script, err := r.Render()
	require.NoError(t, err)

	// One transaction that replaces the table, so the rules are never half
	// there.
	assert.True(t, strings.HasPrefix(script, "table inet fc_scaleset\ndelete table inet fc_scaleset\n"))
	line(t, script, `elements = { 172.16.0.0/16, 0.0.0.0/8, 127.0.0.0/8, 169.254.0.0/16, 224.0.0.0/4, 240.0.0.0/4 }`)
	line(t, script, `elements = { 203.0.113.9 }`)
	line(t, script, `iifname "fcs*" ip saddr != 172.16.0.0/16 drop`)
	line(t, script, `iifname "fcs*" fib daddr type local drop`)
	line(t, script, `ip saddr 172.16.0.0/16 oifname != "fcs*" masquerade`)

	// What's always dropped comes before the exceptions, and the exceptions
	// before the rest of the private ranges and the uplink check.
	never := line(t, script, `ip daddr @never drop`)
	controller := line(t, script, `ip daddr @controller drop`)
	smtp := line(t, script, `tcp dport 25 drop`)
	allowPort := line(t, script, `ip daddr 10.20.0.15/32 meta l4proto { tcp, udp } th dport 443 accept`)
	allowPrefix := line(t, script, `ip daddr 10.30.0.0/24 accept`)
	dns := line(t, script, `ip daddr 10.0.0.2 meta l4proto { tcp, udp } th dport 53 accept`)
	blocked := line(t, script, `ip daddr @blocked drop`)
	uplink := line(t, script, `oifname != "enp34s0" drop`)
	for _, exception := range []int{allowPort, allowPrefix, dns} {
		assert.Less(t, max(never, controller, smtp), exception)
		assert.Less(t, exception, min(blocked, uplink))
	}
	assert.NotContains(t, script, "1.1.1.1", "a public DNS server needs no exception")
}

func TestNetworkRulesWithoutExceptions(t *testing.T) {
	c, err := ParseConfig([]byte(minimal + "network: {uplink: eth0, blockController: false}\n"))
	require.NoError(t, err)
	r, err := c.NetworkRules(context.Background(), net.DefaultResolver)
	require.NoError(t, err)
	assert.Empty(t, r.Controller, "the controller isn't looked up when it isn't blocked")
	script, err := r.Render()
	require.NoError(t, err)
	assert.NotContains(t, script, " accept\n    # 4", "no exceptions")
	assert.NotContains(t, script, "elements = {  }")
}

func TestNetworkRulesRefuseOddInterfaceNames(t *testing.T) {
	r := testRules(t)
	for _, name := range []string{"", `eth0" accept`, "a b", "averyveryverylongname"} {
		r.Uplink = name
		_, err := r.Render()
		assert.Error(t, err, name)
	}
}

func TestTheTapPrefixMustNotMatchHostInterfaces(t *testing.T) {
	r := testRules(t)
	r.TapPrefix, r.Uplink = "e", "eth0"
	_, err := r.Render()
	assert.ErrorContains(t, err, "the uplink eth0 starts with the tap prefix")

	// A fake /sys/class/net: a NIC, a bond, a VLAN, and the agent's taps.
	sys := t.TempDir()
	for _, dir := range []string{"eth0/device", "eth1", "bond0/bonding", "eth1.100", "fcs0", "fcs17", "lo"} {
		require.NoError(t, os.MkdirAll(filepath.Join(sys, dir), 0o755))
	}
	require.NoError(t, os.Symlink("../eth1", filepath.Join(sys, "eth1.100", "lower_eth1")))

	assert.NoError(t, checkTapPrefix("fcs", []string{"lo", "eth0", "bond0", "fcs0", "fcs17"}, sys))
	assert.ErrorContains(t, checkTapPrefix("fcs", []string{"eth0", "fcs0", "fcsvlan"}, sys), "the interface fcsvlan starts with")
	assert.ErrorContains(t, checkTapPrefix("eth", []string{"eth0"}, sys), "eth0", "a NIC with a number, like a tap's")
	assert.ErrorContains(t, checkTapPrefix("bond", []string{"bond0"}, sys), "bond0")
	assert.ErrorContains(t, checkTapPrefix("eth", []string{"eth1.100"}, sys), "eth1.100")
}

func TestDefaultRouteInterface(t *testing.T) {
	routes := `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
enp34s0	0031E941	00000000	0001	0	0	0	C0FFFFFF	0	0	0
enp34s0	00000000	0131E941	0003	0	0	0	00000000	0	0	0
`
	name, err := DefaultRouteInterface(strings.NewReader(routes))
	require.NoError(t, err)
	assert.Equal(t, "enp34s0", name)

	_, err = DefaultRouteInterface(strings.NewReader(strings.Split(routes, "\n")[0]))
	assert.ErrorContains(t, err, "network.uplink")
}

type fakeResolver struct {
	addrs []netip.Addr
	err   error
	asked string
}

func (r *fakeResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	r.asked = network + " " + host
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return r.addrs, r.err
}

func TestControllerAddressesAreResolved(t *testing.T) {
	c, err := ParseConfig([]byte("controller: https://ctl.example.com:8443\nname: a1\nnetwork: {uplink: eth0}\n"))
	require.NoError(t, err)
	v4, v6 := netip.MustParseAddr("203.0.113.9"), netip.MustParseAddr("2001:db8::9")
	for name, tc := range map[string]struct {
		addrs []netip.Addr
		want  string
	}{
		"IPv4 only":  {[]netip.Addr{v4}, "elements = { 203.0.113.9 }"},
		"dual stack": {[]netip.Addr{v6, v4, netip.MustParseAddr("::ffff:203.0.113.10")}, "elements = { 203.0.113.10, 203.0.113.9 }"},
		"IPv6 only":  {[]netip.Addr{v6}, ""},
	} {
		r := &fakeResolver{addrs: tc.addrs}
		rules, err := c.NetworkRules(context.Background(), r)
		require.NoError(t, err, name)
		assert.Equal(t, "ip ctl.example.com", r.asked, "any family")
		script, err := rules.Render()
		require.NoError(t, err)
		set := script[strings.Index(script, "set controller"):strings.Index(script, "# 1.")]
		if tc.want == "" {
			assert.NotContains(t, set, "elements", name+": guests can't reach IPv6 anyway")
		} else {
			assert.Contains(t, set, tc.want, name)
		}
	}

	_, err = c.NetworkRules(context.Background(), &fakeResolver{err: errors.New("no such host")})
	assert.ErrorContains(t, err, "failed to resolve the controller's addresses")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.NetworkRules(ctx, &fakeResolver{addrs: []netip.Addr{v4}})
	assert.ErrorIs(t, err, context.Canceled)
}

func TestControllerHostsAreBlockedToo(t *testing.T) {
	// An all-in-one that other servers join: its agent dials loopback, and
	// guests can't reach the public name either.
	c, err := ParseConfig([]byte(`controller: https://127.0.0.1:8443
name: a1
network:
  uplink: eth0
  controllerHosts: [ctl.example.com, 198.51.100.21, ctl.example.com]
`))
	require.NoError(t, err)
	r := &fakeResolver{addrs: []netip.Addr{netip.MustParseAddr("203.0.113.9")}}
	rules, err := c.NetworkRules(context.Background(), r)
	require.NoError(t, err)
	assert.Equal(t, "ip ctl.example.com", r.asked)
	script, err := rules.Render()
	require.NoError(t, err)
	line(t, script, "elements = { 127.0.0.1, 198.51.100.21, 203.0.113.9 }")

	_, err = c.NetworkRules(context.Background(), &fakeResolver{err: errors.New("no such host")})
	assert.ErrorContains(t, err, "failed to resolve the controller's addresses", "no rules rather than a gap")

	c.Network.BlockController = false
	rules, err = c.NetworkRules(context.Background(), &fakeResolver{err: errors.New("not asked")})
	require.NoError(t, err)
	assert.Empty(t, rules.Controller)
}
