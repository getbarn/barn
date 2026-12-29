package dashboard_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getbarn/barn/internal/dashboard"
)

func TestTheDashboardHasAFavicon(t *testing.T) {
	h := dashboard.Handler(func() string { return "barn.test" }, http.NotFoundHandler(), http.NotFoundHandler())
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w
	}
	if page := get("/").Body.String(); !strings.Contains(page, `<link rel="icon" href="/favicon.svg"`) {
		t.Error("the page doesn't link to /favicon.svg")
	}
	icon := get("/favicon.svg")
	if ct := icon.Header().Get("Content-Type"); ct != "image/svg+xml" {
		t.Errorf("/favicon.svg is served as %q, want image/svg+xml", ct)
	}
}
