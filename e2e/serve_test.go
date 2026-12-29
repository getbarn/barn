package e2e

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getbarn/barn/internal/daemon"
	"github.com/getbarn/barn/internal/gitfixture"
	"github.com/getbarn/barn/internal/paths"
	"github.com/getbarn/barn/internal/testkit"
)

// Caddy's in-memory certificate cache is shared by every daemon in the test
// process, so tests running in parallel must not serve the same Domain: give
// each test's Project its own name.

// processConfig is a barn.toml declaring one Primary Process.
func processConfig(command string) string {
	return fmt.Sprintf("[processes.web]\ncommand = %q\nprimary = true\n", command)
}

func TestLinkedProjectIsServedAtItsDomainOverHTTPS(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	server := testkit.TestServer(t)
	repo := gitfixture.New(t, "serve-basic").
		WriteFile("barn.toml", processConfig(server+" --name web")).
		Commit("declare web Process")

	d.MustRunCLI(repo.Dir, "link")

	res := d.GetServer("https://serve-basic.localhost/hello")
	if res.Name != "web" || res.Path != "/hello" || res.Host != "serve-basic.localhost" || res.ForwardedProto != "https" {
		t.Fatalf("test server saw %+v", res)
	}
}

func TestProcessGetsItsPortThroughPlaceholderAndEnv(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	server := testkit.TestServer(t)
	repo := gitfixture.New(t, "serve-port").
		WriteFile("barn.toml", processConfig(server+" --port={port}")).
		Commit("declare web Process")

	d.MustRunCLI(repo.Dir, "link")

	res := d.GetServer("https://serve-port.localhost/")
	if res.ListenPort == "" || res.ListenPort != res.EnvPort {
		t.Fatalf("Process listened on {port}=%q but PORT=%q; want the same port in both", res.ListenPort, res.EnvPort)
	}
}

func TestProcessGetsAFreshPortOnEveryStart(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	server := testkit.TestServer(t)
	repo := gitfixture.New(t, "serve-fresh-port").
		WriteFile("barn.toml", processConfig(server)).
		Commit("declare web Process")
	d.MustRunCLI(repo.Dir, "link")
	first := d.GetServer("https://serve-fresh-port.localhost/")

	// Something else takes the port while the daemon is down.
	d.Stop()
	squatter, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", first.ListenPort))
	if err != nil {
		t.Fatalf("taking the Process's old port: %v", err)
	}
	defer squatter.Close()
	d.Start()

	second := d.GetServer("https://serve-fresh-port.localhost/")
	if second.ListenPort == first.ListenPort {
		t.Fatalf("Process reused port %s after restart", first.ListenPort)
	}
}

func TestUnknownDomainGetsBarnNotFoundPage(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)

	res := d.Get("https://serve-nothing-here.localhost/some/path")

	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404:\n%s", res.StatusCode, res.Body)
	}
	assertContains(t, res.Body, "Barn")
	assertContains(t, res.Body, "serve-nothing-here.localhost")
	assertContains(t, res.Body, "barn status")
}

func TestProxyForwardsWebSockets(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	server := testkit.TestServer(t)
	repo := gitfixture.New(t, "serve-ws").
		WriteFile("barn.toml", processConfig(server)).
		Commit("declare web Process")
	d.MustRunCLI(repo.Dir, "link")

	// A browser-style upgrade over HTTP/1.1 through the proxy.
	conn, err := tls.Dial("tcp", d.ProxyAddr(), &tls.Config{
		RootCAs: d.CAPool(), ServerName: "serve-ws.localhost", NextProtos: []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: serve-ws.localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Sec-WebSocket-Accept") != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("upgrade response: %d %v", resp.StatusCode, resp.Header)
	}

	for _, msg := range []string{"ping", "and again"} {
		if _, err := conn.Write([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(msg))
		if _, err := io.ReadFull(br, got); err != nil || string(got) != msg {
			t.Fatalf("echo of %q: got %q, %v", msg, got, err)
		}
	}
}

func TestProxyListensOnlyOnLoopback(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)

	host, port, err := net.SplitHostPort(d.ProxyAddr())
	if err != nil {
		t.Fatal(err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Fatalf("proxy listens on %s, want a loopback address", d.ProxyAddr())
	}
	ip := nonLoopbackIP(t)
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), port), 2*time.Second); err == nil {
		conn.Close()
		t.Fatalf("proxy accepted a connection on %s", ip)
	}
}

// nonLoopbackIP returns one of this machine's own non-loopback IPv4
// addresses, or skips the test if it has none.
func nonLoopbackIP(t *testing.T) net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP
		}
	}
	t.Skip("no non-loopback IPv4 address to check")
	return nil
}

func TestDaemonRefusesANonLoopbackProxyAddress(t *testing.T) {
	t.Parallel()
	home := gitfixture.TempDir(t)
	runtimeDir, err := os.MkdirTemp("", "barn-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(runtimeDir) })

	_, err = daemon.Start(daemon.Config{
		Paths:     paths.Paths{StateDir: home, Socket: filepath.Join(runtimeDir, "barn.sock")},
		ProxyAddr: "0.0.0.0:0",
	})

	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("daemon.Start with a non-loopback proxy address: err = %v, want a loopback error", err)
	}
}

func TestPlainHTTPRedirectsToTheSameURLOverHTTPS(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	_, httpsPort, _ := net.SplitHostPort(d.ProxyAddr())
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
	req, err := http.NewRequest(http.MethodGet, "http://"+d.HTTPAddr()+"/orders?page=2", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "serve-redirect.localhost"

	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	if res.StatusCode != http.StatusPermanentRedirect {
		t.Fatalf("status = %d, want 308", res.StatusCode)
	}
	want := "https://serve-redirect.localhost:" + httpsPort + "/orders?page=2"
	if got := res.Header.Get("Location"); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestPlainHTTPOnlyRedirectsLocalhostNames(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	req, err := http.NewRequest(http.MethodGet, "http://"+d.HTTPAddr()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Second,
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("status for example.com = %d, want 404", res.StatusCode)
	}
}

// Laravel 13.46+'s `artisan serve` does this when it has several workers (#158).
func TestServesAProcessThatListensInItsOwnProcessGroup(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	repo := gitfixture.New(t, "serve-own-group").
		WriteFile("barn.toml", processConfig(testkit.TestServer(t)+" --name web --own-group")).
		Commit("server in its own process group")
	d.MustRunCLI(repo.Dir, "link")

	if got := d.GetServer("https://serve-own-group.localhost/one"); got.Name != "web" || got.Path != "/one" {
		t.Fatalf("response = %+v", got)
	}
}

func TestProxyWaitsThroughSelfRestartingProcessInsteadOf502(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	server := testkit.TestServer(t)
	reloadFile := filepath.Join(t.TempDir(), "reload")
	repo := gitfixture.New(t, "serve-reload").
		WriteFile("barn.toml", processConfig(server+" --name web --reload-when "+reloadFile+" --reload-gap 400ms")).
		Commit("reloading dev server")
	d.MustRunCLI(repo.Dir, "link")

	first := d.GetServer("https://serve-reload.localhost/one")
	if first.Name != "web" || first.Path != "/one" {
		t.Fatalf("first request = %+v", first)
	}
	// Trigger an in-process listener reload (closes the port for 400ms without
	// exiting, like php artisan serve / nodemon / Vite reloading config) and
	// wait until the listener is definitely closed before sending the next request.
	if err := os.WriteFile(reloadFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	closed := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(reloadFile + ".closed"); err == nil {
			closed = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !closed {
		t.Fatal("testserver never wrote reload closed marker")
	}
	second := d.GetServer("https://serve-reload.localhost/two")
	if second.Name != "web" || second.Path != "/two" {
		t.Fatalf("request during server reload = %+v", second)
	}
}

func TestBrowserGetsAnErrorPageWhenARunningProcessStopsListening(t *testing.T) {
	t.Parallel()
	d := testkit.StartDaemon(t)
	reloadFile := filepath.Join(t.TempDir(), "reload")
	command := "echo watching-for-changes; exec " + testkit.TestServer(t) + " --name web --reload-when " + reloadFile + " --reload-gap 1h"
	repo := gitfixture.New(t, "serve-stuck").
		WriteFile("barn.toml", "start_timeout = \"1s\"\n"+processConfig(command)).
		Commit("a dev server that stays up without listening after an error")
	d.MustRunCLI(repo.Dir, "link")
	d.GetServer("https://serve-stuck.localhost/")
	writeTestFile(t, reloadFile, "")
	eventually(t, "the server to stop listening", func() bool {
		_, err := os.Stat(reloadFile + ".closed")
		return err == nil
	})

	page := d.Navigate("https://serve-stuck.localhost/")

	if page.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status %d, want 504:\n%s", page.StatusCode, page.Body)
	}
	assertContains(t, page.Body, "accepting connections")
	assertContains(t, page.Body, "stopped accepting connections")
	assertContains(t, page.Body, "within 1s")
	assertContains(t, page.Body, "watching-for-changes")
	if strings.Contains(page.Body, "crashed") {
		t.Errorf("the page says the running Process crashed:\n%s", page.Body)
	}
}
