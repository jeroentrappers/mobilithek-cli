package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type staticToken string

func (s staticToken) AccessToken(context.Context) (string, error) { return string(s), nil }

func TestSearchOffersAndSubscriptions(t *testing.T) {
	var gotAuth, gotBody, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotAuth, gotBody, gotPath = r.Header.Get("Authorization"), string(b), r.URL.Path+"?"+r.URL.RawQuery
		switch {
		case strings.HasSuffix(r.URL.Path, "/offers/search"):
			w.Write([]byte(`{"dataOffers":{"content":[{"publicationId":"1","title":"AFIR-recharging-stat-X","agents":{"publisher":{"name":"X GmbH"}},"dataCategory":"https://w3id.org/mdp/schema/data_categories#FILLING_AND_CHARGING_STATIONS","extra":42}],"totalPages":1,"last":true}}`))
		case strings.HasSuffix(r.URL.Path, "/contracts/search"):
			w.Write([]byte(`{"content":[{"id":1234567890123456789,"dataOfferTitle":"T","contractStatus":"ACTIVE","deliveryMode":"PULL"}],"totalPages":1,"last":true}`))
		case strings.HasSuffix(r.URL.Path, "/contract-details") && r.Method == http.MethodPut:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Tokens: staticToken("tok")}
	ctx := context.Background()

	p, err := c.SearchOffers(ctx, "AFIR", 0, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/mdp-api/mdp-msa-metadata/v2/offers/search?page=0&size=10" || !strings.Contains(gotBody, `"searchString":"AFIR"`) {
		t.Fatalf("path=%s body=%s", gotPath, gotBody)
	}
	o := p.Content[0]
	if o.Publisher() != "X GmbH" || o.Category() != "FILLING_AND_CHARGING_STATIONS" {
		t.Fatalf("offer=%+v", o)
	}
	if raw, _ := json.Marshal(o); !bytes.Contains(raw, []byte(`"extra":42`)) {
		t.Fatalf("raw JSON not preserved: %s", raw)
	}

	subs, err := c.AllSubscriptions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" || len(subs) != 1 || subs[0].ID.String() != "1234567890123456789" {
		t.Fatalf("auth=%q subs=%+v", gotAuth, subs)
	}

	if err := c.SetDelivery(ctx, "5", false, "PUSH", "https://example.org/push?token=s", json.RawMessage(`{"accessProtocol":"HTTPS"}`)); err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	json.Unmarshal([]byte(gotBody), &body)
	dc := body["deliveryConfiguration"].(map[string]any)
	if gotPath != "/mdp-api/mdp-msa-contracts/v1/contracts/5/contract-details?" || dc["deliveryMode"] != "PUSH" || dc["consumerEndpointUrl"] != "https://example.org/push?token=s" {
		t.Fatalf("path=%s body=%s", gotPath, gotBody)
	}
}

func TestErrorStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"nope"}`))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client(), Tokens: staticToken("t")}
	_, err := c.GetOffer(context.Background(), "1")
	var e *Error
	if !errorsAs(err, &e) || e.Status != 403 {
		t.Fatalf("err=%v", err)
	}
}

func errorsAs(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}

func TestPullDecompressesWithoutHeader(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write([]byte(`{"payload":1}`))
	zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("subscriptionId") {
		case "empty":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Write(gz.Bytes()) // gzipped body, no Content-Encoding header
		}
	}))
	defer srv.Close()
	m := &M2M{BaseURL: srv.URL, HTTP: srv.Client()}
	var out bytes.Buffer
	if _, err := m.Pull(context.Background(), "1", &out); err != nil || out.String() != `{"payload":1}` {
		t.Fatalf("out=%q err=%v", out.String(), err)
	}
	if _, err := m.Pull(context.Background(), "empty", io.Discard); err != ErrNoData {
		t.Fatalf("204: %v", err)
	}
}
