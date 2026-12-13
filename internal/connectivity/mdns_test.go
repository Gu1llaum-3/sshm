package connectivity

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Gu1llaum-3/sshm/internal/config"
)

func TestIsMDNSHostname(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"chicken.local", true},
		{"Chicken.LOCAL", true},
		{"chicken.local.", true},
		{"sub.chicken.local", true},
		{"local", false},
		{".local", false},
		{"example.com", false},
		{"192.168.0.57", false},
		{"::1", false},
		{"", false},
	}

	for _, tt := range tests {
		if got := isMDNSHostname(tt.host); got != tt.want {
			t.Errorf("isMDNSHostname(%q) = %v, want %v", tt.host, got, tt.want)
		}
	}
}

func TestFormatResolvedIP(t *testing.T) {
	tests := []struct {
		ip   net.IP
		zone string
		want string
	}{
		{net.IPv4(192, 168, 0, 57), "enp8s0", "192.168.0.57"},
		{net.ParseIP("fe80::1234"), "enp8s0", "fe80::1234%enp8s0"},
		{net.ParseIP("fe80::1234"), "", "fe80::1234"},
		{net.ParseIP("fd00::1234"), "enp8s0", "fd00::1234"},
	}

	for _, tt := range tests {
		if got := formatResolvedIP(tt.ip, tt.zone); got != tt.want {
			t.Errorf("formatResolvedIP(%v, %q) = %q, want %q", tt.ip, tt.zone, got, tt.want)
		}
	}
}

func buildTestMDNSResponse(name string, qtype uint16, ip net.IP, cacheFlush bool, ttl uint32, rcode uint16) []byte {
	labels := strings.Split(strings.TrimSuffix(name, "."), ".")
	var encodedName []byte
	for _, label := range labels {
		encodedName = append(encodedName, byte(len(label)))
		encodedName = append(encodedName, label...)
	}
	encodedName = append(encodedName, 0)

	class := dnsClassIN
	if cacheFlush {
		class |= 0x8000
	}

	var rdata []byte
	if qtype == dnsTypeA {
		rdata = ip.To4()
	} else {
		rdata = ip.To16()
	}

	// Header (12) + Question (len(encodedName)+4) + Answer (compressed pointer 2 + 10 + len(rdata))
	buf := make([]byte, 0, 12+len(encodedName)+4+2+10+len(rdata))
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[2:4], 0x8400|(rcode&0x000F)) // QR=1, AA=1, RCODE
	binary.BigEndian.PutUint16(hdr[4:6], 1)                     // QDCOUNT=1
	binary.BigEndian.PutUint16(hdr[6:8], 1)                     // ANCOUNT=1
	buf = append(buf, hdr...)

	buf = append(buf, encodedName...)
	qtail := make([]byte, 4)
	binary.BigEndian.PutUint16(qtail[0:2], qtype)
	binary.BigEndian.PutUint16(qtail[2:4], dnsClassIN)
	buf = append(buf, qtail...)

	// Answer using compression pointer to offset 12 (0xC00C)
	ans := make([]byte, 12)
	binary.BigEndian.PutUint16(ans[0:2], 0xC00C)
	binary.BigEndian.PutUint16(ans[2:4], qtype)
	binary.BigEndian.PutUint16(ans[4:6], class)
	binary.BigEndian.PutUint32(ans[6:10], ttl)
	binary.BigEndian.PutUint16(ans[10:12], uint16(len(rdata)))
	buf = append(buf, ans...)
	buf = append(buf, rdata...)
	return buf
}

func TestBuildAndParseMDNSResponse(t *testing.T) {
	q, err := buildMDNSQuery("chicken.local", dnsTypeA)
	if err != nil {
		t.Fatalf("buildMDNSQuery failed: %v", err)
	}
	if len(q) < 16 {
		t.Fatalf("query too short: %d", len(q))
	}

	// Query packet (QR=0) should be ignored.
	if ips := parseMDNSResponse(q, "chicken.local"); len(ips) != 0 {
		t.Fatalf("expected query packet to yield no IPs, got %v", ips)
	}

	// Compressed A response with cache-flush bit set.
	respA := buildTestMDNSResponse("chicken.local", dnsTypeA, net.IPv4(192, 168, 0, 57), true, 120, 0)
	ips := parseMDNSResponse(respA, "Chicken.LOCAL.")
	if len(ips) != 1 || !ips[0].Equal(net.IPv4(192, 168, 0, 57)) {
		t.Fatalf("parseMDNSResponse A = %v, want [192.168.0.57]", ips)
	}

	// Non-zero RCODE must be ignored (RFC 6762 §18.11).
	respErr := buildTestMDNSResponse("chicken.local", dnsTypeA, net.IPv4(192, 168, 0, 57), true, 120, 3)
	if ips := parseMDNSResponse(respErr, "chicken.local"); len(ips) != 0 {
		t.Fatalf("expected non-zero RCODE to yield no IPs, got %v", ips)
	}

	// TTL=0 goodbye packet must be ignored (RFC 6762 §10.1).
	respGoodbye := buildTestMDNSResponse("chicken.local", dnsTypeA, net.IPv4(192, 168, 0, 57), true, 0, 0)
	if ips := parseMDNSResponse(respGoodbye, "chicken.local"); len(ips) != 0 {
		t.Fatalf("expected TTL=0 goodbye packet to yield no IPs, got %v", ips)
	}

	// Non-matching hostname should yield no IPs.
	if ips := parseMDNSResponse(respA, "donut.local"); len(ips) != 0 {
		t.Fatalf("expected no IPs for mismatched host, got %v", ips)
	}

	// AAAA response.
	wantV6 := net.ParseIP("fe80::1234")
	respAAAA := buildTestMDNSResponse("ketchup.local", dnsTypeAAAA, wantV6, true, 120, 0)
	ips = parseMDNSResponse(respAAAA, "ketchup.local")
	if len(ips) != 1 || !ips[0].Equal(wantV6) {
		t.Fatalf("parseMDNSResponse AAAA = %v, want [%v]", ips, wantV6)
	}

	// Malformed/truncated/looping packets must not panic.
	for _, bad := range [][]byte{nil, {}, respA[:10], respA[:len(respA)-2], {0, 0, 0x80, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xC0, 0x0C}} {
		_ = parseMDNSResponse(bad, "chicken.local")
	}
}

func TestResolveMDNSOnTargets_MockResponder(t *testing.T) {
	serverConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP failed: %v", err)
	}
	defer serverConn.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			n, clientAddr, err := serverConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 16 {
				continue
			}
			qname, next, ok := parseDNSName(buf[:n], 12)
			if !ok || next+4 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(buf[next : next+2])
			if strings.EqualFold(qname, "chicken.local") && qtype == dnsTypeA {
				resp := buildTestMDNSResponse("chicken.local", dnsTypeA, net.IPv4(192, 168, 0, 57), true, 120, 0)
				_, _ = serverConn.WriteToUDP(resp, clientAddr)
				return
			}
		}
	}()

	targets := []mdnsTarget{{
		localAddr:  &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0},
		remoteAddr: serverConn.LocalAddr().(*net.UDPAddr),
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out := make(chan string, 4)
	if err := resolveMDNSOnTargets(ctx, "chicken.local", targets, out); err != nil {
		t.Fatalf("resolveMDNSOnTargets failed: %v", err)
	}
	close(out)

	got := <-out
	if got != "192.168.0.57" {
		t.Fatalf("got IP %q, want %q", got, "192.168.0.57")
	}
	<-done
}

func TestResolveMDNSOnTargets_IPv6LinkLocalZone(t *testing.T) {
	serverConn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback, Port: 0})
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer serverConn.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			n, clientAddr, err := serverConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			qname, next, ok := parseDNSName(buf[:n], 12)
			if !ok || next+4 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(buf[next : next+2])
			if strings.EqualFold(qname, "ketchup.local") && qtype == dnsTypeAAAA {
				resp := buildTestMDNSResponse("ketchup.local", dnsTypeAAAA, net.ParseIP("fe80::1234"), true, 120, 0)
				_, _ = serverConn.WriteToUDP(resp, clientAddr)
				return
			}
		}
	}()

	targets := []mdnsTarget{{
		localAddr:  &net.UDPAddr{IP: net.IPv6loopback, Port: 0},
		remoteAddr: serverConn.LocalAddr().(*net.UDPAddr),
		zone:       "eth0",
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	out := make(chan string, 4)
	if err := resolveMDNSOnTargets(ctx, "ketchup.local", targets, out); err != nil {
		t.Fatalf("resolveMDNSOnTargets failed: %v", err)
	}
	close(out)

	if got := <-out; got != "fe80::1234%eth0" {
		t.Fatalf("got IP %q, want %q", got, "fe80::1234%eth0")
	}
	<-done
}

func TestPingHost_LocalMDNSFallback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort failed: %v", err)
	}

	pm := NewPingManager(2*time.Second, "")
	pm.mdnsResolver = func(ctx context.Context, name string, out chan<- string) error {
		if name != "nonexistent-test-host.local" {
			t.Errorf("unexpected mDNS lookup for %q", name)
		}
		out <- "127.0.0.1"
		return nil
	}

	host := config.SSHHost{
		Name:     "chicken",
		Hostname: "nonexistent-test-host.local",
		User:     "kal",
		Port:     portStr,
	}

	res := pm.PingHost(context.Background(), host)
	if res.Status != StatusOnline {
		t.Fatalf("PingHost status = %v (err=%v), want %v", res.Status, res.Error, StatusOnline)
	}
}

func TestPingHost_LocalMDNSDualStackFallback(t *testing.T) {
	// Open a reachable listener on 127.0.0.1.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort failed: %v", err)
	}

	// Emit an IPv6 loopback address (not listening on portStr) before the reachable IPv4 address.
	pm := NewPingManager(2*time.Second, "")
	pm.mdnsResolver = func(ctx context.Context, name string, out chan<- string) error {
		out <- "::1"
		out <- "127.0.0.1"
		return nil
	}

	host := config.SSHHost{
		Name:     "dualstack",
		Hostname: "nonexistent-dualstack-test.local",
		User:     "kal",
		Port:     portStr,
	}

	res := pm.PingHost(context.Background(), host)
	if res.Status != StatusOnline {
		t.Fatalf("PingHost status = %v (err=%v), want %v", res.Status, res.Error, StatusOnline)
	}
}

func TestPingHost_LocalMDNSOffline(t *testing.T) {
	pm := NewPingManager(500*time.Millisecond, "")
	pm.mdnsResolver = func(ctx context.Context, name string, out chan<- string) error {
		return errors.New("mDNS lookup failed")
	}

	host := config.SSHHost{
		Name:     "offline-mdns",
		Hostname: "nonexistent-offline-test.local",
		User:     "kal",
		Port:     "22",
	}

	res := pm.PingHost(context.Background(), host)
	if res.Status != StatusOffline {
		t.Fatalf("PingHost status = %v (err=%v), want %v", res.Status, res.Error, StatusOffline)
	}
}
