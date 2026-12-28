package proxy

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"
)

func TestRedirectListensOnIPv6LoopbackBesideIPv4(t *testing.T) {
	// Skip the IPv6 check only if the host has no IPv6 loopback at all.
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	probe.Close()

	r, err := StartRedirect("127.0.0.1:0", "443", func() string { return "localhost" }, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Stop(context.Background())

	_, port, err := net.SplitHostPort(r.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	for _, host := range []string{"127.0.0.1", "::1"} {
		req, err := http.NewRequest(http.MethodGet, "http://"+net.JoinHostPort(host, port)+"/hello", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "shop.localhost"
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET via %s: %v", host, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusPermanentRedirect {
			t.Fatalf("GET via %s: status = %d, want 308", host, resp.StatusCode)
		}
		if got := resp.Header.Get("Location"); got != "https://shop.localhost/hello" {
			t.Fatalf("GET via %s: Location = %q", host, got)
		}
	}

	// Listen/Unlisten on ::1 must not close the companion loopback listener.
	v6 := netip.MustParseAddr("::1")
	if err := r.Listen(v6); err != nil {
		t.Fatalf("Listen(::1): %v", err)
	}
	r.Unlisten(v6)
	conn, err := net.DialTimeout("tcp6", net.JoinHostPort("::1", port), 2*time.Second)
	if err != nil {
		t.Fatalf("dial ::1 after Unlisten(::1): %v", err)
	}
	conn.Close()
}
