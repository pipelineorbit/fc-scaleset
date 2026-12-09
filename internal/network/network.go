// Package network gives each microVM its own tap device and /30 subnet.
//
// Slot i of a prefix such as 172.16.0.0/16 uses the i-th /30 in it: the host
// end of the tap gets the first address and the guest the second. The host
// masquerades guest traffic out of its uplink (the agent's network rules), so the
// network only ever sees the server's own MAC and IP address.
package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// MaxTapPrefixLength keeps tap names within the kernel's 15-character limit
// with room for a slot index up to 99999.
const MaxTapPrefixLength = 10

// Netmask is the dotted mask of every slot's /30.
const Netmask = "255.255.255.252"

// Slot is the network configuration of one microVM.
type Slot struct {
	Index   int
	Tap     string
	HostIP  netip.Addr
	GuestIP netip.Addr
	// GuestMAC is derived from the guest address, so it is unique per slot.
	GuestMAC string
}

// KernelIPArg returns the kernel ip= argument that configures eth0 in the
// guest before init starts, so the same image boots in every slot. Up to two
// DNS servers are passed; the guest image links /etc/resolv.conf to
// /proc/net/pnp, where the kernel lists them.
func (s Slot) KernelIPArg(hostname string, dns []netip.Addr) string {
	fields := []string{s.GuestIP.String(), "", s.HostIP.String(), Netmask, hostname, "eth0", "off"}
	for _, addr := range dns[:min(len(dns), 2)] {
		fields = append(fields, addr.String())
	}
	return "ip=" + strings.Join(fields, ":")
}

// Capacity returns how many /30 slots fit in an IPv4 prefix.
func Capacity(prefix netip.Prefix) int {
	if !prefix.IsValid() || !prefix.Addr().Is4() || prefix.Bits() > 30 {
		return 0
	}
	return 1 << (30 - prefix.Bits())
}

// SlotFor returns the configuration of slot index in prefix.
func SlotFor(prefix netip.Prefix, tapPrefix string, index int) (Slot, error) {
	if index < 0 || index >= Capacity(prefix) {
		return Slot{}, fmt.Errorf("slot %d does not fit in %s", index, prefix)
	}
	base := prefix.Masked().Addr().As4()
	n := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	n += uint32(index) * 4
	guest := addrFromUint32(n + 2)
	g := guest.As4()
	return Slot{
		Index:    index,
		Tap:      tapPrefix + strconv.Itoa(index),
		HostIP:   addrFromUint32(n + 1),
		GuestIP:  guest,
		GuestMAC: fmt.Sprintf("06:00:%02x:%02x:%02x:%02x", g[0], g[1], g[2], g[3]),
	}, nil
}

func addrFromUint32(n uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)})
}

// ErrNoFreeSlot is returned by Acquire when every slot is in use.
var ErrNoFreeSlot = errors.New("no free network slot")

// Allocator hands out slots. It is safe for concurrent use.
type Allocator struct {
	prefix    netip.Prefix
	tapPrefix string
	mu        sync.Mutex
	used      []bool
}

// NewAllocator returns an allocator for size slots of prefix.
func NewAllocator(prefix netip.Prefix, tapPrefix string, size int) (*Allocator, error) {
	if err := ValidateTapPrefix(tapPrefix); err != nil {
		return nil, err
	}
	if capacity := Capacity(prefix); size > capacity {
		return nil, fmt.Errorf("%s has room for %d microVMs, not %d", prefix, capacity, size)
	}
	return &Allocator{prefix: prefix.Masked(), tapPrefix: tapPrefix, used: make([]bool, size)}, nil
}

// Acquire reserves the lowest free slot.
func (a *Allocator) Acquire() (Slot, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, used := range a.used {
		if used {
			continue
		}
		slot, err := SlotFor(a.prefix, a.tapPrefix, i)
		if err != nil {
			return Slot{}, err
		}
		a.used[i] = true
		return slot, nil
	}
	return Slot{}, ErrNoFreeSlot
}

// Release frees a slot. Releasing a free or unknown slot does nothing.
func (a *Allocator) Release(slot Slot) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if slot.Index >= 0 && slot.Index < len(a.used) {
		a.used[slot.Index] = false
	}
}

// Free returns the number of free slots.
func (a *Allocator) Free() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	free := 0
	for _, used := range a.used {
		if !used {
			free++
		}
	}
	return free
}

// ValidateTapPrefix checks that tap names built from prefix are valid
// interface names.
func ValidateTapPrefix(prefix string) error {
	if prefix == "" || len(prefix) > MaxTapPrefixLength {
		return fmt.Errorf("tap prefix must be 1 to %d characters", MaxTapPrefixLength)
	}
	for _, r := range prefix {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return fmt.Errorf("tap prefix %q may only contain a-z, 0-9 and -", prefix)
		}
	}
	// Otherwise prefix "fcs1" slot 0 (fcs10) would look like slot 10 of
	// prefix "fcs", and one instance's cleanup would delete the other's taps.
	if last := prefix[len(prefix)-1]; last >= '0' && last <= '9' {
		return fmt.Errorf("tap prefix %q must not end in a digit", prefix)
	}
	return nil
}

// Runner runs a command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs commands with os/exec.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// Taps creates and deletes tap devices with iproute2.
type Taps struct {
	Run Runner
}

// Create adds the slot's tap device, owned by uid and gid so an unprivileged
// Firecracker can open it, and brings it up with the host address.
func (t Taps) Create(ctx context.Context, slot Slot, uid, gid int) error {
	// A tap left behind by a crash would make "add" fail.
	if err := t.Delete(ctx, slot.Tap); err != nil {
		return err
	}
	steps := [][]string{
		{"ip", "tuntap", "add", "dev", slot.Tap, "mode", "tap", "user", strconv.Itoa(uid), "group", strconv.Itoa(gid)},
		{"ip", "addr", "add", slot.HostIP.String() + "/30", "dev", slot.Tap},
		{"ip", "link", "set", "dev", slot.Tap, "up"},
	}
	for _, step := range steps {
		if _, err := t.Run(ctx, step[0], step[1:]...); err != nil {
			_ = t.Delete(context.WithoutCancel(ctx), slot.Tap)
			return err
		}
	}
	return nil
}

// Delete removes a tap device. Removing one that doesn't exist is not an error.
func (t Taps) Delete(ctx context.Context, name string) error {
	out, err := t.Run(ctx, "ip", "link", "delete", "dev", name)
	if err != nil && strings.Contains(string(out), "Cannot find device") {
		return nil
	}
	return err
}

// List returns the existing tap devices that slots with this prefix would
// use: the prefix followed only by digits.
func (t Taps) List(ctx context.Context, prefix string) ([]string, error) {
	out, err := t.Run(ctx, "ip", "-o", "link", "show")
	if err != nil {
		return nil, err
	}
	var names []string
	for line := range strings.SplitSeq(string(out), "\n") {
		// "12: fcs0: <BROADCAST,MULTICAST,UP,LOWER_UP> mtu 1500 ..."
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimSuffix(fields[1], ":"), "@")
		if IsSlotTap(prefix, name) {
			names = append(names, name)
		}
	}
	return names, nil
}

// IsSlotTap reports whether name is prefix followed by a slot index.
func IsSlotTap(prefix, name string) bool {
	rest, ok := strings.CutPrefix(name, prefix)
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
