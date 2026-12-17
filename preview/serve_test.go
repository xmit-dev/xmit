package preview

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestRedirectQuery(t *testing.T) {
	dir := t.TempDir()
	const cfg = `
[[redirects]]
from = "^/old/(.*)$"
to = "/new/$1"

[[redirects]]
from = "^/login$"
to = "https://example.com/signin?lang=en#form"
permanent = true
`
	if err := os.WriteFile(filepath.Join(dir, "xmit.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	h := &handler{directory: dir}
	for _, tt := range []struct {
		request  string
		status   int
		location string
	}{
		{"/old/page?foo=bar&foo=a%2Fb+c", http.StatusTemporaryRedirect, "/new/page?foo=bar&foo=a%2Fb+c"},
		{"/login?foo=bar", http.StatusMovedPermanently, "https://example.com/signin?lang=en&foo=bar#form"},
		{"/login", http.StatusMovedPermanently, "https://example.com/signin?lang=en#form"},
	} {
		t.Run(tt.request, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tt.request, nil))
			if got := w.Header().Get("Location"); w.Code != tt.status || got != tt.location {
				t.Errorf("got %d %q, want %d %q", w.Code, got, tt.status, tt.location)
			}
		})
	}
}
