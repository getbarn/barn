package service

import (
	"bytes"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"strconv"
)

// Host-network backend port range for proxied Services. Kept below the
// Supervisor's 20000–29999 HTTP Process range and Linux's default ephemeral
// range (32768–60999) so backend ports rarely collide across restarts.
const (
	minBackendPort = 15000
	maxBackendPort = 19999
)

// pickBackendPort selects a free TCP port on host in [minBackendPort, maxBackendPort],
// starting from a deterministic hash of key so restarting a Service reuses
// the same backend port (avoiding container recreation) whenever possible.
// Any port in avoid is skipped.
func pickBackendPort(host, key string, avoid ...int) (int, error) {
	span := maxBackendPort - minBackendPort + 1
	h := fnv.New32a()
	h.Write([]byte(key))
	start := int(h.Sum32() % uint32(span))
	for i := range span {
		port := minBackendPort + (start+i)%span
		if containsPort(avoid, port) {
			continue
		}
		if portFree(host, port) {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free loopback port between %d and %d on %s", minBackendPort, maxBackendPort, host)
}

func containsPort(ports []int, p int) bool {
	for _, x := range ports {
		if x == p {
			return true
		}
	}
	return false
}

// portFree reports whether host:port can be bound for TCP listening now.
func portFree(host string, port int) bool {
	if port <= 0 {
		return false
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// hasEstablishedTCP reports whether any ESTABLISHED TCP socket in
// /proc/net/tcp or /proc/net/tcp6 has local address matching host:port (plus
// ::1:port when host is 127.0.0.1). Used in direct (service_proxy = false)
// mode so Barn doesn't idle-stop a Service container while clients are
// connected directly to it.
func hasEstablishedTCP(host string, port int) bool {
	ip := net.ParseIP(host)
	var v4Targets [][]byte
	var v6Targets [][]byte
	portHex := fmt.Sprintf(":%04X", port)
	if ip4 := ip.To4(); ip4 != nil {
		hexIP := fmt.Sprintf("%02X%02X%02X%02X", ip4[3], ip4[2], ip4[1], ip4[0])
		v4Targets = append(v4Targets, []byte(hexIP+portHex))
		// IPv4-mapped IPv6 address (::ffff:a.b.c.d) in /proc/net/tcp6.
		v6Targets = append(v6Targets, []byte("0000000000000000FFFF0000"+hexIP+portHex))
		if ip4.Equal(net.IPv4(127, 0, 0, 1)) {
			v6Targets = append(v6Targets, []byte("00000000000000000000000001000000"+portHex))
		}
	} else if ip16 := ip.To16(); ip16 != nil {
		hexIP := make([]byte, 0, 32+len(portHex))
		for word := range 4 {
			off := word * 4
			hexIP = fmt.Appendf(hexIP, "%02X%02X%02X%02X", ip16[off+3], ip16[off+2], ip16[off+1], ip16[off])
		}
		v6Targets = append(v6Targets, append(hexIP, portHex...))
	}
	if len(v4Targets) > 0 {
		if data, err := os.ReadFile("/proc/net/tcp"); err == nil && procHasEstablishedAddr(data, v4Targets) {
			return true
		}
	}
	if len(v6Targets) > 0 {
		if data, err := os.ReadFile("/proc/net/tcp6"); err == nil && procHasEstablishedAddr(data, v6Targets) {
			return true
		}
	}
	return false
}

// procHasEstablishedAddr scans /proc/net/tcp{,6} lines for a local_address
// matching any entry in targets with socket state "01" (TCP_ESTABLISHED).
func procHasEstablishedAddr(data []byte, targets [][]byte) bool {
	if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
		data = data[nl+1:]
	} else {
		return false
	}
	for len(data) > 0 {
		line := data
		if nl := bytes.IndexByte(data, '\n'); nl >= 0 {
			line = data[:nl]
			data = data[nl+1:]
		} else {
			data = nil
		}
		f := bytes.Fields(line)
		if len(f) < 4 || !bytes.Equal(f[3], []byte("01")) {
			continue
		}
		for _, want := range targets {
			if bytes.Equal(f[1], want) {
				return true
			}
		}
	}
	return false
}
