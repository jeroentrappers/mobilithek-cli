package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuthURLAndRedirect(t *testing.T) {
	l, err := NewLogin(DefaultIssuer)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(l.AuthURL())
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("client_id") != ClientID || q.Get("redirect_uri") != RedirectURI || q.Get("code_challenge_method") != "S256" || q.Get("state") != l.State {
		t.Fatalf("unexpected auth URL query: %v", q)
	}
	code, err := l.CodeFromRedirect(" " + RedirectURI + "?state=" + l.State + "&session_state=x&code=abc\n")
	if err != nil || code != "abc" {
		t.Fatalf("code=%q err=%v", code, err)
	}
	if _, err := l.CodeFromRedirect(RedirectURI + "#state=" + l.State + "&code=frag"); err != nil {
		t.Fatalf("fragment redirect: %v", err)
	}
	if _, err := l.CodeFromRedirect(RedirectURI + "?state=other&code=abc"); err == nil {
		t.Fatal("state mismatch accepted")
	}
	if _, err := l.CodeFromRedirect(RedirectURI + "?error=access_denied&state=" + l.State); err == nil {
		t.Fatal("error redirect accepted")
	}
}

func TestExchangeRefreshAndStore(t *testing.T) {
	var lastForm url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/protocol/openid-connect/token") {
			http.NotFound(w, r)
			return
		}
		r.ParseForm()
		lastForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		if r.PostForm.Get("refresh_token") == "dead" {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant","error_description":"Session not active"}`))
			return
		}
		w.Write([]byte(`{"access_token":"at-` + r.PostForm.Get("grant_type") + `","refresh_token":"rt","expires_in":300,"refresh_expires_in":1800}`))
	}))
	defer srv.Close()

	l := &Login{Issuer: srv.URL, Verifier: "v", State: "s"}
	tok, err := l.Exchange(context.Background(), srv.Client(), "c")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "at-authorization_code" || lastForm.Get("code_verifier") != "v" || !tok.Valid() {
		t.Fatalf("tok=%+v form=%v", tok, lastForm)
	}

	st := &Store{Path: filepath.Join(t.TempDir(), "x", "token.json")}
	tok.Expiry = time.Now().Add(-time.Minute) // force a refresh
	if err := st.Save(tok); err != nil {
		t.Fatal(err)
	}
	src := &Source{Store: st, HTTP: srv.Client()}
	at, err := src.AccessToken(context.Background())
	if err != nil || at != "at-refresh_token" {
		t.Fatalf("at=%q err=%v", at, err)
	}
	if saved, _ := st.Load(); saved.AccessToken != "at-refresh_token" {
		t.Fatal("refreshed token not persisted")
	}

	_, err = Refresh(context.Background(), srv.Client(), &Token{RefreshToken: "dead", Issuer: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("expected not-logged-in error, got %v", err)
	}
	if err := st.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(); err != ErrNotLoggedIn {
		t.Fatalf("after delete: %v", err)
	}
}
