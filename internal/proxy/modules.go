package proxy

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp/reverseproxy"
	"github.com/caddyserver/caddy/v2/modules/caddytls"

	"github.com/getbarn/barn/internal/rootdomain"
)

// Two small Caddy modules connect the fixed Caddy config to Barn: a handler
// that asks the Router where each request goes, and a permission check for
// on-demand certificates.

func init() {
	caddy.RegisterModule(routeHandler{})
	caddy.RegisterModule(certPermission{})
}

// routeHandler (http.handlers.barn) runs before reverse_proxy. It answers
// requests for unknown Domains itself, and for .localhost names while the
// Root Domain is another one, and otherwise tells reverse_proxy which
// upstream to dial.
type routeHandler struct {
	// Proxy is the id of the Proxy whose Router to ask.
	Proxy string `json:"proxy"`

	router     Router
	rootDomain func() string
	serves     func(string) bool
}

func (routeHandler) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "http.handlers.barn", New: func() caddy.Module { return new(routeHandler) }}
}

func (h *routeHandler) Provision(caddy.Context) error {
	cfg, err := configFor(h.Proxy)
	h.router, h.rootDomain, h.serves = cfg.Router, cfg.RootDomain, cfg.Serves
	return err
}

func (h *routeHandler) ServeHTTP(w http.ResponseWriter, r *http.Request, next caddyhttp.Handler) error {
	domain := requestDomain(r)
	if root := h.rootDomain(); !rootdomain.IsDefault(root) && rootdomain.Covers(rootdomain.Default, domain) {
		writeLocalhost(w, r, domain, root, h.serves)
		return nil
	}
	if isPageLoad(r) {
		if primary, ok := h.router.RedirectTarget(domain); ok {
			redirectToPrimaryDomain(w, r, primary)
			return nil
		}
		if pr, ok := h.router.(PageLoadRecorder); ok && !isFramed(r) {
			pr.PageLoaded(domain)
		}
	}
	defer h.router.Begin(domain)()
	// Preparing has no time limit, so a browser page load is shown the
	// Preparing page rather than held through it. Otherwise every request
	// is held until the Process is up.
	addr, err := h.router.Upstream(r.Context(), domain, !isNavigation(r))
	if se, ok := errors.AsType[*StartError](err); ok {
		writeStartErrorPage(w, domain, se)
		return nil
	}
	if se, ok := errors.AsType[*PreparationError](err); ok {
		writePreparationErrorPage(w, domain, se)
		return nil
	}
	switch {
	case errors.Is(err, ErrPreparing):
		writePreparingPage(w, domain)
		return nil
	case errors.Is(err, ErrUnknownDomain):
		writePage(w, http.StatusNotFound, "Nothing is served here",
			fmt.Sprintf("Barn doesn't serve anything at <code>%s</code>.", html.EscapeString(domain)),
			"Run <code>barn status</code> to see the Linked Projects and their Domains.")
		return nil
	case err != nil:
		writePage(w, http.StatusBadGateway, "Can't reach this Domain's Process",
			fmt.Sprintf("Barn couldn't forward the request for <code>%s</code>:", html.EscapeString(domain)),
			"<pre>"+html.EscapeString(err.Error())+"</pre>")
		return nil
	}
	if sr, ok := h.router.(StaticRouter); ok && serveStatic(w, r, sr.StaticDir(domain)) {
		return nil
	}
	caddyhttp.SetVar(r.Context(), upstreamVar, addr)
	err = next.ServeHTTP(w, r)
	// A request its client gave up on fails too: that says nothing about the
	// Process.
	if err != nil && r.Context().Err() == nil {
		if inv, ok := h.router.(UpstreamInvalidator); ok {
			switch {
			case isDialError(err):
				// A cached-ready Process may have temporarily closed its port to
				// reload (e.g. nodemon, artisan serve, Vite config reload) or
				// restarted on a new port: invalidate readiness, wait for it to
				// accept connections again, and retry before returning 502.
				// The app never got the request (at most a GET that Go itself
				// had already resent), so any method may be repeated. A client
				// that gives up on an HTTP/1.1 request with a body during the
				// wait isn't noticed: Go only sees that once the body is read.
				inv.InvalidateUpstream(domain, addr)
				retryAddr, uerr := h.router.Upstream(r.Context(), domain, !isNavigation(r))
				if uerr != nil {
					return h.writeUpstreamError(w, domain, uerr)
				}
				caddyhttp.SetVar(r.Context(), upstreamVar, retryAddr)
				return next.ServeHTTP(w, r)
			case (r.Method == http.MethodGet || r.Method == http.MethodHead) && isUpstreamReset(err):
				// If Barn just restarted the Process onto a new port while an
				// idempotent GET/HEAD was hitting the old port's SIGTERM, retry
				// once ONLY when Upstream now points to a different port.
				retryAddr, uerr := h.router.Upstream(r.Context(), domain, !isNavigation(r))
				if uerr == nil && retryAddr != addr {
					caddyhttp.SetVar(r.Context(), upstreamVar, retryAddr)
					return next.ServeHTTP(w, r)
				}
			}
		}
	}
	return err
}

func (h *routeHandler) writeUpstreamError(w http.ResponseWriter, domain string, err error) error {
	if se, ok := errors.AsType[*StartError](err); ok {
		writeStartErrorPage(w, domain, se)
		return nil
	}
	if se, ok := errors.AsType[*PreparationError](err); ok {
		writePreparationErrorPage(w, domain, se)
		return nil
	}
	switch {
	case errors.Is(err, ErrPreparing):
		writePreparingPage(w, domain)
		return nil
	case errors.Is(err, ErrUnknownDomain):
		writePage(w, http.StatusNotFound, "Nothing is served here",
			fmt.Sprintf("Barn doesn't serve anything at <code>%s</code>.", html.EscapeString(domain)),
			"Run <code>barn status</code> to see the Linked Projects and their Domains.")
		return nil
	default:
		writePage(w, http.StatusBadGateway, "Can't reach this Domain's Process",
			fmt.Sprintf("Barn couldn't forward the request for <code>%s</code>:", html.EscapeString(domain)),
			"<pre>"+html.EscapeString(err.Error())+"</pre>")
		return nil
	}
}

// isDialError reports whether reverse_proxy couldn't connect to the Process,
// even if only on Go's own second attempt at a GET. Caddy's DialError has no Unwrap: errors.Is and
// errors.As can't see the ECONNREFUSED or *net.OpError inside it.
func isDialError(err error) bool {
	_, ok := errors.AsType[reverseproxy.DialError](err)
	return ok
}

func isUpstreamReset(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// serveStatic serves the file under dir that r asks for, if r is a GET or
// HEAD for an existing regular file that isn't a .php script, as Laravel's
// server.php does, and reports whether it did. Symlinks are followed (Laravel's
// public/storage is one); the request path can't climb out of dir.
func serveStatic(w http.ResponseWriter, r *http.Request, dir string) bool {
	if dir == "" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	p := r.URL.Path
	if strings.HasSuffix(p, "/") || strings.HasSuffix(strings.ToLower(p), ".php") {
		return false
	}
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(path.Clean("/"+p))))
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
	return true
}

// requestDomain is the request's host without any port, lowercased.
func requestDomain(r *http.Request) string {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func writePage(w http.ResponseWriter, status int, title string, paragraphs ...string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<!doctype html>\n<html><head><meta charset=\"utf-8\"><title>%s · Barn</title></head><body>\n<h1>%s</h1>\n",
		html.EscapeString(title), html.EscapeString(title))
	for _, p := range paragraphs {
		fmt.Fprintf(w, "<p>%s</p>\n", p)
	}
	fmt.Fprint(w, "<p><small>Barn</small></p>\n</body></html>\n")
}

// certPermission (tls.permission.barn) allows on-demand certificates,
// under the localhost Root Domain, for every .localhost name, so unknown
// names can be shown the "nothing is served here" page. Under any other
// Root Domain it allows them only for the names Barn serves
// (Config.Serves), and for the .localhost names that move to one, for the
// page naming their new URL: anyone reaching the proxy can't have it issue
// certificates for any name (ADR-0009).
type certPermission struct {
	// Proxy is the id of the Proxy whose Root Domain to ask.
	Proxy string `json:"proxy"`

	rootDomain func() string
	serves     func(string) bool
}

func (certPermission) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{ID: "tls.permission.barn", New: func() caddy.Module { return new(certPermission) }}
}

func (c *certPermission) Provision(caddy.Context) error {
	cfg, err := configFor(c.Proxy)
	c.rootDomain, c.serves = cfg.RootDomain, cfg.Serves
	return err
}

func (c *certPermission) CertificateAllowed(_ context.Context, name string) error {
	name = strings.ToLower(name)
	root := c.rootDomain()
	if rootdomain.Covers(rootdomain.Default, name) {
		if rootdomain.IsDefault(root) {
			return nil
		}
		if moved := rootdomain.Move(name, rootdomain.Default, root); c.serves != nil && !c.serves(moved) {
			return fmt.Errorf("Barn serves nothing at %s, nor at %s under the Root Domain", name, moved)
		}
		return nil
	}
	switch {
	case !rootdomain.Covers(root, name):
		return fmt.Errorf("%s is not %s or a name under it", name, root)
	case c.serves != nil && !c.serves(name):
		return fmt.Errorf("Barn serves nothing at %s", name)
	}
	return nil
}

var (
	_ caddyhttp.MiddlewareHandler = (*routeHandler)(nil)
	_ caddy.Provisioner           = (*routeHandler)(nil)
	_ caddytls.OnDemandPermission = (*certPermission)(nil)
	_ caddy.Provisioner           = (*certPermission)(nil)
)
