package agent

import (
	"context"
	"net"
	"net/netip"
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
