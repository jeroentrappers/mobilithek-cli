package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

const DefaultM2MURL = "https://m2m.mobilithek.info/mobilithek/api/v1.0"

// M2M pulls subscription data over Mobilithek's machine-to-machine
// interface, authenticated with the organisation's client certificate.
type M2M struct {
	BaseURL string
	HTTP    *http.Client
}

// NewM2M loads a PEM certificate and key.
func NewM2M(certFile, keyFile string) (*M2M, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("client certificate: %w", err)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	tr.DisableCompression = true // we ask for gzip ourselves and decode below
	return &M2M{BaseURL: DefaultM2MURL, HTTP: &http.Client{Transport: tr, Timeout: 10 * time.Minute}}, nil
}

// ErrNoData is returned when the publisher has nothing for this subscription
// yet (HTTP 204).
var ErrNoData = fmt.Errorf("no data published for this subscription (HTTP 204)")

// Pull writes the current payload of a pull subscription to w, decompressed.
func (m *M2M) Pull(ctx context.Context, subscriptionID string, w io.Writer) (int64, error) {
	u := m.BaseURL + "/subscription?" + url.Values{"subscriptionId": {subscriptionID}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := m.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return 0, ErrNoData
	case resp.StatusCode/100 != 2:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return 0, &Error{Method: "GET", URL: u, Status: resp.StatusCode, Body: string(b)}
	}
	// Some publishers' payloads arrive gzipped without a Content-Encoding
	// header, so sniff the magic bytes rather than trust the header.
	br := bufio.NewReader(resp.Body)
	var r io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return 0, err
		}
		defer gz.Close()
		r = gz
	}
	return io.Copy(w, r)
}
