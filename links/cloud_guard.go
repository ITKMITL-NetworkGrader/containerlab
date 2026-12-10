package links

// NTG-249: a macvlan puts a student's router on the faculty LAN. Before the interface goes UP,
// containerlab installs an nft egress guard in the router's netns that only lets the router's
// own MAC/IP out, so the router cannot spoof, serve DHCP, or reach other routers in the pool.
// An interface that cannot get a guard never goes UP.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

const (
	EnvCloudIP   = "NG_CLOUD_IP"
	EnvCloudPool = "NG_CLOUD_POOL"
	EnvCloudRate = "NG_CLOUD_RATE"
	// NTG-681: admin switches, both off by default (the rules then match NTG-249 exactly).
	// EnvCloudPeers lets the router reach other routers' Cloud IPs; EnvCloudRouted lets it send
	// from addresses outside EnvCloudNet (its inside networks, no NAT) and implies EnvCloudPeers,
	// since a routed hop is a neighbour's Cloud IP. Inside EnvCloudNet only its own IP may be a
	// source, lab management addresses never are, and ARP stays limited to its own IP and MAC.
	EnvCloudPeers  = "NG_CLOUD_PEERS"
	EnvCloudRouted = "NG_CLOUD_ROUTED"
	EnvCloudNet    = "NG_CLOUD_NET"

	// CloudIPInUse prefixes the error when the address already answers on the LAN or is held by
	// another macvlan on this host; Elysia moves the session to another address.
	CloudIPInUse = "NG_CLOUD_IP_IN_USE"

	// mgmtSupernet holds every lab's management network (Elysia topology-builder); a routed
	// router must not put those addresses on the faculty LAN.
	mgmtSupernet       = "172.20.0.0/16"
	cloudGuardTable    = "ng_cloud"
	cloudSink          = "ngsink"
	defaultCloudRateMB = 10
)

// CloudRegistryDir holds one file per guarded interface, read by ng-cloud-watch on the host.
var CloudRegistryDir = "/run/ng-cloud"

// EnvNode is implemented by container nodes; the guard reads its addresses from the node env.
type EnvNode interface {
	GetEnv() map[string]string
}

type cloudGuard struct {
	dev                 string
	mac                 net.HardwareAddr
	ip                  netip.Addr
	poolFirst, poolLast netip.Addr
	rateMB              int
	peers               bool
	routedNet           netip.Prefix // valid only when routed traffic is allowed
}

func cloudGuardFromEnv(env map[string]string, dev string, mac net.HardwareAddr) (*cloudGuard, error) {
	if len(mac) != 6 {
		return nil, fmt.Errorf("macvlan %s: no MAC address", dev)
	}
	ip, err := netip.ParseAddr(env[EnvCloudIP])
	if err != nil || !ip.Is4() {
		return nil, fmt.Errorf("macvlan %s: node env %s=%q must be an IPv4 address",
			dev, EnvCloudIP, env[EnvCloudIP])
	}
	first, last, ok := strings.Cut(env[EnvCloudPool], "-")
	pf, err1 := netip.ParseAddr(first)
	pl, err2 := netip.ParseAddr(last)
	if !ok || err1 != nil || err2 != nil || !pf.Is4() || !pl.Is4() || pl.Less(pf) {
		return nil, fmt.Errorf("macvlan %s: node env %s=%q must be <first>-<last>",
			dev, EnvCloudPool, env[EnvCloudPool])
	}
	if ip.Less(pf) || pl.Less(ip) {
		return nil, fmt.Errorf("macvlan %s: %s %s is outside the pool %s",
			dev, EnvCloudIP, ip, env[EnvCloudPool])
	}
	rate := defaultCloudRateMB
	if v, set := env[EnvCloudRate]; set {
		rate, err = strconv.Atoi(v)
		if err != nil || rate < 1 || rate > 100 {
			return nil, fmt.Errorf("macvlan %s: node env %s=%q must be 1-100 (MB/s)",
				dev, EnvCloudRate, v)
		}
	}
	g := &cloudGuard{dev: dev, mac: mac, ip: ip, poolFirst: pf, poolLast: pl, rateMB: rate}
	if g.peers, err = envSwitch(env, EnvCloudPeers); err != nil {
		return nil, fmt.Errorf("macvlan %s: %w", dev, err)
	}
	routed, err := envSwitch(env, EnvCloudRouted)
	if err != nil {
		return nil, fmt.Errorf("macvlan %s: %w", dev, err)
	}
	if routed {
		n, err := netip.ParsePrefix(env[EnvCloudNet])
		if err != nil || !n.Addr().Is4() || n.Masked() != n || !n.Contains(ip) || !n.Contains(pf) || !n.Contains(pl) {
			return nil, fmt.Errorf("macvlan %s: node env %s=%q must be the IPv4 network (e.g. 10.0.38.0/24) holding %s and the pool",
				dev, EnvCloudNet, env[EnvCloudNet], ip)
		}
		g.routedNet = n
		g.peers = true
	}
	return g, nil
}

// envSwitch reads an on/off env: unset or "0" is off, "1" is on, anything else is refused.
func envSwitch(env map[string]string, key string) (bool, error) {
	switch v := env[key]; v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("node env %s=%q must be 0 or 1", key, v)
	}
}

// rules is one nft transaction: it replaces any table left from an earlier install.
// Blocked frames go to the sink instead of being dropped: a drop in the egress hook returns
// ENOBUFS to the sender, and iouyap stops forwarding every IOS port on a send error. A frame
// stolen by fwd reports success and never reaches the uplink.
func (g *cloudGuard) rules() string {
	peers := fmt.Sprintf("\t\tip daddr %s-%s ip daddr != %s fwd to %q\n", g.poolFirst, g.poolLast, g.ip, cloudSink)
	if g.peers {
		peers = ""
	}
	// Default: only the router's own IP may be a source, and DHCP from it is dropped.
	ipOut := fmt.Sprintf(`		ip saddr %[1]s udp sport { 67, 68 } fwd to %[2]q
		ip saddr %[1]s udp dport { 67, 68 } fwd to %[2]q
		ether type ip ip saddr %[1]s accept
`, g.ip, cloudSink)
	if g.routedNet.IsValid() {
		// Routed: any source outside the Cloud network (no claim on a LAN address), and DHCP
		// from any source is dropped, not only from the router's own IP.
		ipOut = fmt.Sprintf(`		ip saddr %[1]s ip saddr != %[2]s fwd to %[3]q
		ip saddr %[4]s fwd to %[3]q
		ip protocol udp udp sport { 67, 68 } fwd to %[3]q
		ip protocol udp udp dport { 67, 68 } fwd to %[3]q
		ether type ip accept
`, g.routedNet, g.ip, cloudSink, mgmtSupernet)
	}
	return fmt.Sprintf(`table netdev %[1]s
delete table netdev %[1]s
table netdev %[1]s {
	chain out {
		type filter hook egress device %[2]q priority 0; policy drop;
		ether saddr != %[3]s fwd to %[6]q
%[7]s		limit rate over %[5]d mbytes/second fwd to %[6]q
%[8]s		ether type arp arp saddr ether %[3]s arp saddr ip %[4]s accept
		fwd to %[6]q
	}
}
`, cloudGuardTable, g.dev, g.mac, g.ip, g.rateMB, cloudSink, peers, ipOut)
}

// ensureSink creates the dummy that swallows blocked frames in the calling thread's netns.
func ensureSink() error {
	l, err := netlink.LinkByName(cloudSink)
	if err == nil && l.Type() != "dummy" {
		// anything else could carry blocked frames somewhere
		return fmt.Errorf("%s exists and is a %s, not a dummy", cloudSink, l.Type())
	}
	if err != nil {
		if err := netlink.LinkAdd(&netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: cloudSink}}); err != nil {
			return fmt.Errorf("create %s: %w", cloudSink, err)
		}
		if l, err = netlink.LinkByName(cloudSink); err != nil {
			return err
		}
	}
	return netlink.LinkSetUp(l)
}

// currentNetnsPath names the netns of the calling thread; valid only inside ns.Do.
func currentNetnsPath() string {
	return fmt.Sprintf("/proc/%d/task/%d/ns/net", os.Getpid(), unix.Gettid())
}

func nftIn(nsPath, stdin string, args ...string) (string, error) {
	cmd := exec.Command("nsenter", append([]string{"--net=" + nsPath, "nft"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	// stdout only: ng-cloud-watch hashes the same listing
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("nft %s: %w: %s", strings.Join(args, " "), err, stderr.String())
	}
	return string(out), nil
}

// install loads the guard into the calling thread's netns (call it inside ns.Do) and records it
// for ng-cloud-watch. The caller holds the cloud lock.
func (g *cloudGuard) install() error {
	nsPath := currentNetnsPath()
	if err := ensureSink(); err != nil {
		return err
	}
	if _, err := nftIn(nsPath, g.rules(), "-f", "-"); err != nil {
		return err
	}
	listing, err := nftIn(nsPath, "", "list", "table", "netdev", cloudGuardTable)
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Stat(nsPath, &st); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(listing))
	if err := os.MkdirAll(CloudRegistryDir, 0o700); err != nil {
		return err
	}
	// one line, read by the shell watcher: ip mac sha256 dev
	entry := fmt.Sprintf("%s %s %s %s\n", g.ip, g.mac, hex.EncodeToString(sum[:]), g.dev)
	return os.WriteFile(cloudRegistryPath(st.Ino, g.dev), []byte(entry), 0o600)
}

func cloudRegistryPath(nsInode uint64, dev string) string {
	return filepath.Join(CloudRegistryDir, fmt.Sprintf("%d-%s", nsInode, dev))
}

// currentCloudRecord is the registry path for dev in the calling thread's netns.
func currentCloudRecord(dev string) (string, error) {
	var st unix.Stat_t
	if err := unix.Stat(currentNetnsPath(), &st); err != nil {
		return "", err
	}
	return cloudRegistryPath(st.Ino, dev), nil
}

// lockCloud serializes guard installs with ng-cloud-watch, which holds the same lock.
func lockCloud() (unlock func(), err error) {
	if err := os.MkdirAll(CloudRegistryDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(CloudRegistryDir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// guardAndUp installs the guard for an interface already named and addressed in the calling
// thread's netns, then brings it up. env comes from the node that owns the netns. The caller
// holds the cloud lock.
func guardAndUp(link netlink.Link, env map[string]string) error {
	g, err := cloudGuardFromEnv(env, link.Attrs().Name, link.Attrs().HardwareAddr)
	if err != nil {
		return err
	}
	// one table per netns guards one device: a second macvlan would replace the first's rules
	links, err := netlink.LinkList()
	if err != nil {
		return err
	}
	for _, other := range links {
		if other.Type() == "macvlan" && other.Attrs().Index != link.Attrs().Index {
			return fmt.Errorf("macvlan %s: netns already has macvlan %s", g.dev, other.Attrs().Name)
		}
	}
	var st unix.Stat_t
	if err := unix.Stat(currentNetnsPath(), &st); err != nil {
		return err
	}
	// a router restored after a stop or recreate gets no ARP probe, but must not come up on an
	// address another router on this host took meanwhile
	held, err := cloudIPHeldLocally(g.ip, st.Ino, g.dev)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("%s %s", CloudIPInUse, g.ip)
	}
	if err := g.install(); err != nil {
		return fmt.Errorf("macvlan %s: guard: %w", g.dev, err)
	}
	return netlink.LinkSetUp(link)
}

func nodeEnv(n Node) map[string]string {
	if en, ok := n.(EnvNode); ok {
		return en.GetEnv()
	}
	return nil
}

// cloudIPHeldLocally reports whether a macvlan on this host, other than self (netns inode, dev),
// carries a MAC a guard for ip was installed with. Parked and stopped routers count: their
// macvlan sits DOWN in a parking netns with the same MAC. The caller holds the cloud lock.
func cloudIPHeldLocally(ip netip.Addr, selfNs uint64, selfDev string) (bool, error) {
	entries, err := os.ReadDir(CloudRegistryDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	macs := map[string]bool{}
	for _, e := range entries {
		data, err := os.ReadFile(filepath.Join(CloudRegistryDir, e.Name()))
		if err != nil {
			continue
		}
		if f := strings.Fields(string(data)); len(f) == 4 && f[0] == ip.String() {
			macs[f[1]] = true
		}
	}
	if len(macs) == 0 {
		return false, nil
	}
	paths, _ := filepath.Glob("/run/netns/*") // clab names every container and parking netns here
	for _, p := range paths {
		var st unix.Stat_t
		if unix.Stat(p, &st) != nil {
			continue
		}
		h, err := ns.GetNS(p)
		if err != nil {
			continue
		}
		held := false
		_ = h.Do(func(ns.NetNS) error {
			all, err := netlink.LinkList()
			if err != nil {
				return err
			}
			for _, l := range all {
				if l.Type() != "macvlan" || !macs[l.Attrs().HardwareAddr.String()] {
					continue
				}
				if st.Ino == selfNs && l.Attrs().Name == selfDev {
					continue
				}
				held = true
			}
			return nil
		})
		h.Close()
		if held {
			return true, nil
		}
	}
	return false, nil
}

// checkCloudIPFree fails with CloudIPInUse when ip is held by another macvlan on this host or
// answers ARP on the host's uplink. The caller holds the cloud lock.
func checkCloudIPFree(ctx context.Context, uplink string, ip netip.Addr) error {
	held, err := cloudIPHeldLocally(ip, 0, "")
	if err != nil {
		return err
	}
	if !held {
		held, err = arpProbe(ctx, uplink, ip)
		if err != nil {
			return fmt.Errorf("ARP probe for %s on %s: %w", ip, uplink, err)
		}
	}
	if held {
		return fmt.Errorf("%s %s", CloudIPInUse, ip)
	}
	return nil
}

func htons(v uint16) uint16 { return v<<8 | v>>8 }

// arpProbeFrame is an RFC 5227 probe: sender IP 0.0.0.0, so no neighbour learns anything.
func arpProbeFrame(src net.HardwareAddr, ip netip.Addr) []byte {
	f := make([]byte, 42)
	copy(f[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(f[6:12], src)
	f[12], f[13] = 0x08, 0x06
	copy(f[14:22], []byte{0, 1, 8, 0, 6, 4, 0, 1}) // ethernet, IPv4, request
	copy(f[22:28], src)
	t := ip.As4()
	copy(f[38:42], t[:])
	return f
}

// arpClaims reports whether frame is an ARP packet whose sender is ip: a reply, or another
// host's announcement.
func arpClaims(frame []byte, ip netip.Addr) bool {
	if len(frame) < 42 || frame[12] != 0x08 || frame[13] != 0x06 {
		return false
	}
	t := ip.As4()
	return string(frame[28:32]) == string(t[:])
}

func arpProbe(ctx context.Context, ifname string, ip netip.Addr) (bool, error) {
	ifi, err := net.InterfaceByName(ifname)
	if err != nil {
		return false, err
	}
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(htons(unix.ETH_P_ARP)))
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	sa := &unix.SockaddrLinklayer{Protocol: htons(unix.ETH_P_ARP), Ifindex: ifi.Index}
	if err := unix.Bind(fd, sa); err != nil {
		return false, err
	}
	tv := unix.NsecToTimeval((200 * time.Millisecond).Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return false, err
	}
	frame := arpProbeFrame(ifi.HardwareAddr, ip)
	buf := make([]byte, 128)
	// two probes, one second apart, listening for two seconds
	start := time.Now()
	for sent := 0; time.Since(start) < 2*time.Second; {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if sent < 2 && time.Since(start) >= time.Duration(sent)*time.Second {
			if err := unix.Sendto(fd, frame, 0, sa); err != nil {
				return false, err
			}
			sent++
		}
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
				continue
			}
			return false, err
		}
		if arpClaims(buf[:n], ip) {
			return true, nil
		}
	}
	return false, nil
}
