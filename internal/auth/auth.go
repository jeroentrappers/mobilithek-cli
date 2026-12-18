// Package auth logs in to the Mobilithek portal (a Keycloak realm) the same
// way its web app does, and keeps the resulting tokens on disk.
//
// The portal's client does not allow the device-code flow and only accepts
// redirects back to mobilithek.info, so login is an authorization-code flow
// with PKCE where the user pastes the final browser address back into the CLI.
// The CLI never sees the user's password.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultIssuer = "https://mobilithek.info/auth/realms/MDP"
	ClientID      = "Platform"
	// RedirectURI is any address under https://mobilithek.info/ that the realm
	// accepts. This one is a plain 404 from Keycloak itself: unlike paths the
	// web app serves, no JavaScript runs there to rewrite the address bar, so
	// the code stays visible for the user to copy.
	RedirectURI = "https://mobilithek.info/auth/realms/MDP/cli-callback"
)

// Token is what we persist between runs.
type Token struct {
	AccessToken   string    `json:"access_token"`
	RefreshToken  string    `json:"refresh_token"`
	Expiry        time.Time `json:"expiry"`
	RefreshExpiry time.Time `json:"refresh_expiry,omitempty"`
	Issuer        string    `json:"issuer"`
}

// Valid reports whether the access token is usable for at least another 30s.
func (t *Token) Valid() bool {
	return t != nil && t.AccessToken != "" && time.Until(t.Expiry) > 30*time.Second
}

// Login holds the state of one login attempt between printing the URL and
// receiving the pasted redirect.
type Login struct {
	Issuer   string
	Verifier string
	State    string
}

// NewLogin creates a PKCE verifier and state.
func NewLogin(issuer string) (*Login, error) {
	v, err := randomString(48)
	if err != nil {
		return nil, err
	}
	s, err := randomString(16)
	if err != nil {
		return nil, err
	}
	return &Login{Issuer: issuer, Verifier: v, State: s}, nil
}

// AuthURL is the address the user opens in a browser.
func (l *Login) AuthURL() string {
	sum := sha256.Sum256([]byte(l.Verifier))
	q := url.Values{
		"client_id":             {ClientID},
		"response_type":         {"code"},
		"response_mode":         {"query"},
		"scope":                 {"openid"},
		"redirect_uri":          {RedirectURI},
		"state":                 {l.State},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	return l.Issuer + "/protocol/openid-connect/auth?" + q.Encode()
}

// CodeFromRedirect extracts the authorization code from the address the
// browser ended up on, checking the state.
func (l *Login) CodeFromRedirect(pasted string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(pasted))
	if err != nil {
		return "", fmt.Errorf("not a URL: %w", err)
	}
	q := u.Query()
	if q.Get("code") == "" && u.Fragment != "" {
		q, _ = url.ParseQuery(u.Fragment)
	}
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("login failed: %s %s", e, q.Get("error_description"))
	}
	if q.Get("state") != l.State {
		return "", errors.New("state mismatch: paste the address from this login attempt")
	}
	code := q.Get("code")
	if code == "" {
		return "", errors.New("no code in the pasted address")
	}
	return code, nil
}

// Exchange trades the code for tokens.
func (l *Login) Exchange(ctx context.Context, hc *http.Client, code string) (*Token, error) {
	return tokenRequest(ctx, hc, l.Issuer, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {ClientID},
		"code":          {code},
		"redirect_uri":  {RedirectURI},
		"code_verifier": {l.Verifier},
	})
}

// Refresh gets a new access token with the refresh token.
func Refresh(ctx context.Context, hc *http.Client, t *Token) (*Token, error) {
	if t == nil || t.RefreshToken == "" {
		return nil, ErrNotLoggedIn
	}
	issuer := t.Issuer
	if issuer == "" {
		issuer = DefaultIssuer
	}
	return tokenRequest(ctx, hc, issuer, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {ClientID},
		"refresh_token": {t.RefreshToken},
	})
}

// ErrNotLoggedIn means there is no usable session; run `mobilithek login`.
var ErrNotLoggedIn = errors.New("not logged in (run: mobilithek login)")

func tokenRequest(ctx context.Context, hc *http.Client, issuer string, form url.Values) (*Token, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresIn        int    `json:"expires_in"`
		RefreshExpiresIn int    `json:"refresh_expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("token endpoint: HTTP %d: %w", resp.StatusCode, err)
	}
	if body.Error != "" {
		if body.Error == "invalid_grant" && form.Get("grant_type") == "refresh_token" {
			return nil, fmt.Errorf("session expired: %w", ErrNotLoggedIn)
		}
		return nil, fmt.Errorf("token endpoint: %s: %s", body.Error, body.ErrorDescription)
	}
	if resp.StatusCode != http.StatusOK || body.AccessToken == "" {
		return nil, fmt.Errorf("token endpoint: HTTP %d", resp.StatusCode)
	}
	now := time.Now()
	t := &Token{
		AccessToken:  body.AccessToken,
		RefreshToken: body.RefreshToken,
		Expiry:       now.Add(time.Duration(body.ExpiresIn) * time.Second),
		Issuer:       issuer,
	}
	if body.RefreshExpiresIn > 0 {
		t.RefreshExpiry = now.Add(time.Duration(body.RefreshExpiresIn) * time.Second)
	}
	return t, nil
}

// Store reads and writes the token file.
type Store struct{ Path string }

// DefaultStore keeps the token under the user's config directory.
func DefaultStore() (*Store, error) {
	if p := os.Getenv("MOBILITHEK_TOKEN_FILE"); p != "" {
		return &Store{Path: p}, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, err
	}
	return &Store{Path: filepath.Join(dir, "mobilithek", "token.json")}, nil
}

func (s *Store) Load() (*Token, error) {
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotLoggedIn
	}
	if err != nil {
		return nil, err
	}
	var t Token
	if err := json.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	return &t, nil
}

func (s *Store) Save(t *Token) error {
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

func (s *Store) Delete() error {
	err := os.Remove(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Source hands out a valid access token, refreshing and persisting as needed.
type Source struct {
	Store *Store
	HTTP  *http.Client
	tok   *Token
}

func (s *Source) AccessToken(ctx context.Context) (string, error) {
	if s.tok == nil {
		t, err := s.Store.Load()
		if err != nil {
			return "", err
		}
		s.tok = t
	}
	if s.tok.Valid() {
		return s.tok.AccessToken, nil
	}
	t, err := Refresh(ctx, s.HTTP, s.tok)
	if err != nil {
		return "", err
	}
	if err := s.Store.Save(t); err != nil {
		return "", err
	}
	s.tok = t
	return t.AccessToken, nil
}

func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
