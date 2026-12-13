package connectivity

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	mdnsPort        = 5353
	mdnsRetryDelay  = 250 * time.Millisecond
	dnsTypeA        = uint16(1)
	dnsTypeAAAA     = uint16(28)
	dnsClassIN      = uint16(1)
	dnsResponseFlag = uint16(0x8000)
)

var (
	mdnsIPv4Addr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}
	mdnsIPv6IP   = net.ParseIP("ff02::fb")
)

type mdnsTarget struct {
	localAddr  *net.UDPAddr
	remoteAddr *net.UDPAddr
	zone       string
}

// isMDNSHostname reports whether host is a .local mDNS hostname.
func isMDNSHostname(host string) bool {
	trimmed := strings.ToLower(strings.TrimSuffix(host, "."))
	return strings.HasSuffix(trimmed, ".local") && len(trimmed) > len(".local")
}

// buildMDNSQuery constructs a single-question RFC 6762 mDNS query packet for name and qtype.
func buildMDNSQuery(name string, qtype uint16) ([]byte, error) {
	trimmed := strings.TrimSuffix(name, ".")
	if trimmed == "" {
		return nil, errors.New("empty hostname")
	}

	var qname []byte
	for _, label := range strings.Split(trimmed, ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil, fmt.Errorf("invalid DNS label %q", label)
		}
		qname = append(qname, byte(len(label)))
		qname = append(qname, label...)
	}
	qname = append(qname, 0)

	buf := make([]byte, 12+len(qname)+4)
	binary.BigEndian.PutUint16(buf[4:6], 1) // QDCOUNT = 1
	copy(buf[12:], qname)
	off := 12 + len(qname)
	binary.BigEndian.PutUint16(buf[off:off+2], qtype)
	binary.BigEndian.PutUint16(buf[off+2:off+4], dnsClassIN)
	return buf, nil
}

func parseDNSName(msg []byte, off int) (string, int, bool) {
	var parts []string
	nextOff := -1
	jumped := 0
	for off < len(msg) {
		l := int(msg[off])
		if l == 0 {
			if nextOff == -1 {
				nextOff = off + 1
			}
			return strings.Join(parts, "."), nextOff, true
		}
		if l&0xC0 == 0xC0 {
			if off+1 >= len(msg) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(msg[off:off+2]) & 0x3FFF)
			if ptr >= len(msg) {
				return "", 0, false
			}
			if nextOff == -1 {
				nextOff = off + 2
			}
			off = ptr
			jumped++
			if jumped > 10 {
				return "", 0, false
			}
			continue
		}
		if l > 63 {
			return "", 0, false
		}
		off++
		if off+l > len(msg) {
			return "", 0, false
		}
		parts = append(parts, string(msg[off:off+l]))
		off += l
	}
	return "", 0, false
}

// parseMDNSResponse extracts A and AAAA addresses matching wantName from an mDNS response packet.
// IPv4 addresses are returned before IPv6 addresses when both are present in the same packet.
func parseMDNSResponse(msg []byte, wantName string) []net.IP {
	if len(msg) < 12 {
		return nil
	}
	flags := binary.BigEndian.Uint16(msg[2:4])
	// Must be a response (QR=1) with RCODE=0 (RFC 6762 §18.11).
	if flags&dnsResponseFlag == 0 || flags&0x000F != 0 {
		return nil
	}

	qd := int(binary.BigEndian.Uint16(msg[4:6]))
	an := int(binary.BigEndian.Uint16(msg[6:8]))
	ns := int(binary.BigEndian.Uint16(msg[8:10]))
	ar := int(binary.BigEndian.Uint16(msg[10:12]))

	off := 12
	for range qd {
		var ok bool
		_, off, ok = parseDNSName(msg, off)
		if !ok || off+4 > len(msg) {
			return nil
		}
		off += 4
	}

	want := strings.TrimSuffix(wantName, ".")
	var v4, v6 []net.IP
	for range an + ns + ar {
		name, next, ok := parseDNSName(msg, off)
		if !ok || next+10 > len(msg) {
			break
		}
		rtype := binary.BigEndian.Uint16(msg[next : next+2])
		rclass := binary.BigEndian.Uint16(msg[next+2 : next+4])
		ttl := binary.BigEndian.Uint32(msg[next+4 : next+8])
		rdlen := int(binary.BigEndian.Uint16(msg[next+8 : next+10]))
		rdataStart := next + 10
		rdataEnd := rdataStart + rdlen
		if rdataEnd > len(msg) {
			break
		}

		// Mask out the mDNS cache-flush bit (0x8000) and ignore TTL=0 goodbye records (RFC 6762 §10.1).
		if ttl > 0 && (rclass&0x7FFF) == dnsClassIN && strings.EqualFold(strings.TrimSuffix(name, "."), want) {
			switch {
			case rtype == dnsTypeA && rdlen == net.IPv4len:
				v4 = append(v4, append(net.IP(nil), msg[rdataStart:rdataEnd]...))
			case rtype == dnsTypeAAAA && rdlen == net.IPv6len:
				v6 = append(v6, append(net.IP(nil), msg[rdataStart:rdataEnd]...))
			}
		}
		off = rdataEnd
	}

	return append(v4, v6...)
}

func defaultMDNSTargets() []mdnsTarget {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var targets []mdnsTarget
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 ||
			iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}

		// Pick at most one IPv4 and one IPv6 address (preferring link-local) per interface.
		var ip4, ip6 net.IP
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
				continue
			}
			if v4 := ipNet.IP.To4(); v4 != nil {
				if ip4 == nil {
					ip4 = v4
				}
			} else if ip6 == nil || (!ip6.IsLinkLocalUnicast() && ipNet.IP.IsLinkLocalUnicast()) {
				ip6 = ipNet.IP
			}
		}

		if ip4 != nil {
			targets = append(targets, mdnsTarget{
				localAddr:  &net.UDPAddr{IP: ip4, Port: 0},
				remoteAddr: mdnsIPv4Addr,
				zone:       iface.Name,
			})
		}
		if ip6 != nil {
			localZone := ""
			if ip6.IsLinkLocalUnicast() {
				localZone = iface.Name
			}
			targets = append(targets, mdnsTarget{
				localAddr:  &net.UDPAddr{IP: ip6, Zone: localZone, Port: 0},
				remoteAddr: &net.UDPAddr{IP: mdnsIPv6IP, Port: mdnsPort, Zone: iface.Name},
				zone:       iface.Name,
			})
		}
	}
	return targets
}

func formatResolvedIP(ip net.IP, zone string) string {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4.String()
	}
	if ip.IsLinkLocalUnicast() && zone != "" {
		return ip.String() + "%" + zone
	}
	return ip.String()
}

// resolveMDNS performs one-shot RFC 6762 §6.7 mDNS lookups for a .local hostname without CGO,
// streaming discovered IP addresses to out until all interface probes finish or ctx is done.
func resolveMDNS(ctx context.Context, name string, out chan<- string) error {
	return resolveMDNSOnTargets(ctx, name, defaultMDNSTargets(), out)
}

func resolveMDNSOnTargets(ctx context.Context, name string, targets []mdnsTarget, out chan<- string) error {
	if len(targets) == 0 {
		return fmt.Errorf("no multicast interfaces available for mDNS lookup of %s", name)
	}

	queryA, err := buildMDNSQuery(name, dnsTypeA)
	if err != nil {
		return err
	}
	queryAAAA, err := buildMDNSQuery(name, dnsTypeAAAA)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	started := 0
	for _, t := range targets {
		network, query := "udp4", queryA
		if t.remoteAddr.IP.To4() == nil {
			network, query = "udp6", queryAAAA
		}
		conn, err := net.ListenUDP(network, t.localAddr)
		if err != nil {
			continue
		}
		if network == "udp4" && t.remoteAddr.IP.IsMulticast() {
			_ = setIPv4MulticastIF(conn, t.localAddr.IP)
		}

		started++
		wg.Add(1)
		go func(c *net.UDPConn, target mdnsTarget, q []byte) {
			defer wg.Done()
			stopClose := context.AfterFunc(ctx, func() { _ = c.Close() })
			defer func() {
				stopClose()
				_ = c.Close()
			}()

			if _, err := c.WriteToUDP(q, target.remoteAddr); err != nil {
				return
			}
			retryTimer := time.AfterFunc(mdnsRetryDelay, func() {
				if ctx.Err() == nil {
					_, _ = c.WriteToUDP(q, target.remoteAddr)
				}
			})
			defer retryTimer.Stop()

			buf := make([]byte, 1500)
			for {
				n, _, err := c.ReadFromUDP(buf)
				if err != nil {
					return
				}
				if ips := parseMDNSResponse(buf[:n], name); len(ips) > 0 {
					for _, ip := range ips {
						select {
						case out <- formatResolvedIP(ip, target.zone):
						case <-ctx.Done():
							return
						}
					}
					return
				}
			}
		}(conn, t, query)
	}

	if started == 0 {
		return fmt.Errorf("no multicast sockets available for mDNS lookup of %s", name)
	}
	wg.Wait()
	return ctx.Err()
}
