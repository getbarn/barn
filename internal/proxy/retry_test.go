package proxy

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// restartingRouter stands in for a Process that restarts on a new port while
// a request is on its way: Upstream returns old until a request has failed
// on it, then new.
type restartingRouter struct {
	old, new string

	mu          sync.Mutex
	calls       int
	invalidated []string
}

func (r *restartingRouter) Upstream(context.Context, string, bool) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls == 1 {
		return r.old, nil
	}
	return r.new, nil
}

func (r *restartingRouter) Begin(string) func() { return func() {} }

func (r *restartingRouter) RedirectTarget(string) (string, bool) { return "", false }

func (r *restartingRouter) InvalidateUpstream(_, addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidated = append(r.invalidated, addr)
}

// closedPort is an address nothing listens on.
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// resettingPort is an address that closes each connection once it has read
// the request, as a Process killed mid-request does.
func resettingPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Read(make([]byte, 4096))
			conn.Close()
		}
	}()
	return ln.Addr().String()
}

// These go through the real reverse_proxy, since what matters is how Caddy
// wraps the errors the retry looks for.
func TestARequestIsRetriedOnTheNewPortWhenItsProcessRestarts(t *testing.T) {
	for _, tt := range []struct {
		name, method string
		old          func(*testing.T) string
		wantStatus   int
		invalidates  bool
	}{
		{"GET to a closed port", http.MethodGet, closedPort, http.StatusOK, true},
		// Nothing was sent, so repeating a POST is safe.
		{"POST to a closed port", http.MethodPost, closedPort, http.StatusOK, true},
		{"GET cut off mid-request", http.MethodGet, resettingPort, http.StatusOK, false},
		// The Process may have acted on it already.
		{"POST cut off mid-request", http.MethodPost, resettingPort, http.StatusBadGateway, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(w, r.Body)
			}))
			defer app.Close()
			router := &restartingRouter{old: tt.old(t), new: app.Listener.Addr().String()}
			p, err := Start(Config{Addr: "127.0.0.1:0", StorageDir: t.TempDir(), Router: router})
			if err != nil {
				t.Fatal(err)
			}
			defer p.Stop()

			client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, p.Addr().String())
				},
			}}
			defer client.CloseIdleConnections()
			body := ""
			if tt.method == http.MethodPost {
				body = "name=barn"
			}
			req, err := http.NewRequest(tt.method, "https://shop.localhost/", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			got, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if res.StatusCode != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body %q", res.StatusCode, tt.wantStatus, got)
			}
			if tt.wantStatus == http.StatusOK && string(got) != body {
				t.Errorf("the app got body %q, want %q", got, body)
			}
			router.mu.Lock()
			defer router.mu.Unlock()
			if invalidated := len(router.invalidated) == 1 && router.invalidated[0] == router.old; invalidated != tt.invalidates {
				t.Errorf("invalidated %q, want the old address: %v", router.invalidated, tt.invalidates)
			}
		})
	}
}
