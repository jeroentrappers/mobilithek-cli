package browser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestCaptureRedirect drives a real headless browser. It runs only when
// MOBILITHEK_BROWSER_TEST=1, since CI machines usually have no Chrome.
func TestCaptureRedirect(t *testing.T) {
	if os.Getenv("MOBILITHEK_BROWSER_TEST") != "1" {
		t.Skip("set MOBILITHEK_BROWSER_TEST=1 to run against a local Chrome")
	}
	path, err := Find()
	if err != nil {
		t.Skip(err)
	}
	extraArgs = []string{"--headless=new"}
	defer func() { extraArgs = nil }()

	const prefix = "https://callback.invalid/cb"
	// A login page that, after one hop, redirects to the callback address.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		http.Redirect(w, r, prefix+"?state=s&code=abc", http.StatusFound)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	got, err := CaptureRedirect(ctx, path, t.TempDir(), srv.URL+"/start", prefix)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, prefix) || !strings.Contains(got, "code=abc") {
		t.Fatalf("captured %q", got)
	}
}
