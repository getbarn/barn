package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
)

// Host-network backend port range for proxied Services. Kept below the
// Supervisor's 20000–29999 HTTP Process range and Linux's default ephemeral
// range (32768–60999) so backend ports rarely collide across restarts.
const (
	minBackendPort = 15000
	maxBackendPort = 19999
)

// backendPorts tracks ports currently reserved by host-network Services in
// this process, backed by cross-process flock files in a user-private lock
// directory so concurrent Service starts (and parallel test daemons) never
// pick the same backend port before a container binds it.
var backendPorts = struct {
	sync.Mutex
	held map[int]*os.File
}{held: map[int]*os.File{}}

// resolvePortLockDir picks a stable, user-private lock directory independent
// of TMPDIR: $XDG_RUNTIME_DIR/barn-service-ports first (per-user tmpfs on
// Linux), then <UserCacheDir>/barn/service-ports, then /tmp/barn-service-ports-<uid>.
func resolvePortLockDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		return filepath.Join(dir, "barn-service-ports")
	}
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "barn", "service-ports")
	}
	return fmt.Sprintf("/tmp/barn-service-ports-%d", os.Geteuid())
}

// strictBackendListen binds without SO_REUSEADDR so a port in TIME_WAIT or
// bound by another loopback process is treated as occupied.
var strictBackendListen = net.ListenConfig{
	Control: func(_, _ string, c syscall.RawConn) error {
		var sockErr error
		if err := c.Control(func(fd uintptr) {
			sockErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 0)
		}); err != nil {
			return err
		}
		return sockErr
	},
}

// portReservation holds a cross-process lock on a host-network backend port
// until the Service stops or fails to start.
type portReservation struct {
	port int
	lock *os.File
}

func (r *portReservation) release() {
	if r == nil || r.port == 0 {
		return
	}
	backendPorts.Lock()
	if backendPorts.held[r.port] == r.lock {
		delete(backendPorts.held, r.port)
	}
	backendPorts.Unlock()
	if r.lock != nil {
		r.lock.Close()
		r.lock = nil
	}
	r.port = 0
}

func releaseReservations(res []*portReservation) {
	for _, r := range res {
		r.release()
	}
}

// reserveSpecificBackendPort reserves port on host if no Barn instance holds
// it. When allowInUse is false, it also verifies port is currently free to
// bind; allowInUse is true when adopting or reusing an already-running
// container's own backend port.
func reserveSpecificBackendPort(host string, port int, allowInUse bool) (*portReservation, bool) {
	if port < minBackendPort || port > maxBackendPort {
		return nil, false
	}
	backendPorts.Lock()
	defer backendPorts.Unlock()
	if backendPorts.held[port] != nil {
		return nil, false
	}
	dir, err := ensurePortLockDir()
	if err != nil {
		return nil, false
	}
	lock, err := flockBackendPort(dir, port)
	if err != nil || lock == nil {
		return nil, false
	}
	if !allowInUse && !portFreeStrict(host, port) {
		lock.Close()
		return nil, false
	}
	backendPorts.held[port] = lock
	return &portReservation{port: port, lock: lock}, true
}

// reserveBackendPort selects and reserves a free TCP port on host in
// [minBackendPort, maxBackendPort], starting from a deterministic hash of key
// so restarting a Service reuses the same backend port whenever possible.
// Any port in avoid is skipped.
func reserveBackendPort(host, key string, avoid ...int) (*portReservation, error) {
	backendPorts.Lock()
	defer backendPorts.Unlock()
	dir, err := ensurePortLockDir()
	if err != nil {
		return nil, fmt.Errorf("reserving a backend port: %w", err)
	}
	span := maxBackendPort - minBackendPort + 1
	h := fnv.New32a()
	h.Write([]byte(key))
	start := int(h.Sum32() % uint32(span))
	var lockErr error
	for i := range span {
		port := minBackendPort + (start+i)%span
		if containsPort(avoid, port) || backendPorts.held[port] != nil {
			continue
		}
		lock, err := flockBackendPort(dir, port)
		if err != nil {
			lockErr = err
			continue
		}
		if lock == nil {
			continue
		}
		if !portFreeStrict(host, port) {
			lock.Close()
			continue
		}
		backendPorts.held[port] = lock
		return &portReservation{port: port, lock: lock}, nil
	}
	if lockErr != nil {
		return nil, fmt.Errorf("reserving a backend port: %w", lockErr)
	}
	return nil, fmt.Errorf("no free loopback port between %d and %d on %s", minBackendPort, maxBackendPort, host)
}

func ensurePortLockDir() (string, error) {
	dir := resolvePortLockDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("lock directory %s is not a real directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return "", fmt.Errorf("lock directory %s is not owned by the current user", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return "", fmt.Errorf("securing lock directory %s: %w", dir, err)
		}
	}
	return dir, nil
}

func flockBackendPort(dir string, port int) (*os.File, error) {
	p := filepath.Join(dir, strconv.Itoa(port))
	// O_NOFOLLOW rejects symlinks and O_NONBLOCK prevents opening a pre-existing
	// FIFO from blocking while backendPorts.Mutex is held.
	fd, err := syscall.Open(p, syscall.O_RDONLY|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), p)
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.Mode().IsRegular() || !ok || st.Uid != uint32(os.Geteuid()) {
		f.Close()
		return nil, fmt.Errorf("lock file %s is not a user-owned regular file", p)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, nil
		}
		return nil, err
	}
	return f, nil
}

func containsPort(ports []int, p int) bool {
	for _, x := range ports {
		if x == p {
			return true
		}
	}
	return false
}

// portFreeStrict reports whether host:port can be bound for TCP listening now
// without SO_REUSEADDR. Holding syscall.ForkLock.RLock across Listen and Close
// prevents a concurrent fork/exec in this process from inheriting the probe
// socket briefly and causing EADDRINUSE when the container binds the same port
// moments later.
func portFreeStrict(host string, port int) bool {
	if port <= 0 {
		return false
	}
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	ln, err := strictBackendListen.Listen(context.Background(), "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// portFreeListener reports whether no other listener currently owns host:port
// (using standard SO_REUSEADDR so Barn's own held wake-up client connection
// during a direct-mode handoff does not look like a conflicting listener).
func portFreeListener(host string, port int) bool {
	if port <= 0 {
		return false
	}
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// parseHostPort extracts the host and port from a "host:port" address.
func parseHostPort(addr string) (string, int, bool) {
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, false
	}
	port, err := strconv.Atoi(p)
	if err != nil || port <= 0 {
		return "", 0, false
	}
	return h, port, true
}

// hasEstablishedTCP reports whether any ESTABLISHED TCP socket in
// /proc/net/tcp or /proc/net/tcp6 has local address matching host:port (plus
// ::1:port when host is 127.0.0.1). ok is false if the kernel socket table
// could not be read, so callers can fail conservatively instead of stopping
// an active direct-mode Service.
func hasEstablishedTCP(host string, port int) (active bool, ok bool) {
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
	} else {
		return false, false
	}
	checked := false
	if len(v4Targets) > 0 {
		data, err := os.ReadFile("/proc/net/tcp")
		if err != nil {
			return false, false
		}
		checked = true
		if procHasEstablishedAddr(data, v4Targets) {
			return true, true
		}
	}
	if len(v6Targets) > 0 {
		data, err := os.ReadFile("/proc/net/tcp6")
		if err == nil {
			checked = true
			if procHasEstablishedAddr(data, v6Targets) {
				return true, true
			}
		} else if !errors.Is(err, fs.ErrNotExist) || len(v4Targets) == 0 {
			// Missing /proc/net/tcp6 on an IPv4-only kernel is fine; any
			// unexpected read/permission error (or missing tcp6 for an IPv6
			// target) fails conservatively so an active Service isn't stopped.
			return false, false
		}
	}
	return false, checked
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
