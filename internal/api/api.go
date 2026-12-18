// Package api talks to the Mobilithek portal's REST API (the endpoints the
// mobilithek.info web app uses) and to its machine-to-machine data interface.
//
// The portal API is not formally documented; shapes here follow what the web
// app sends and receives. Fields we don't model are kept as raw JSON so the
// CLI's --json output stays complete.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const DefaultBaseURL = "https://mobilithek.info"

// TokenSource supplies a bearer token for calls that need a login.
type TokenSource interface {
	AccessToken(ctx context.Context) (string, error)
}

type Client struct {
	BaseURL   string
	HTTP      *http.Client
	Tokens    TokenSource // nil: anonymous calls only
	UserAgent string
}

// Error is a non-2xx answer from the portal.
type Error struct {
	Method, URL string
	Status      int
	Body        string
}

func (e *Error) Error() string {
	b := strings.TrimSpace(e.Body)
	if len(b) > 300 {
		b = b[:300] + "…"
	}
	return fmt.Sprintf("%s %s: HTTP %d %s", e.Method, e.URL, e.Status, b)
}

func (c *Client) svc(service string, version int, path string) string {
	return fmt.Sprintf("%s/mdp-api/%s/v%d/%s", strings.TrimRight(c.BaseURL, "/"), service, version, path)
}

const (
	svcMetadata  = "mdp-msa-metadata"
	svcContracts = "mdp-msa-contracts"
	svcUsers     = "mdp-msa-users"
)

func (c *Client) do(ctx context.Context, method, u string, auth bool, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if auth || c.Tokens != nil {
		if c.Tokens == nil {
			return fmt.Errorf("%s needs a login", u)
		}
		tok, err := c.Tokens.AccessToken(ctx)
		if err != nil {
			if auth {
				return err
			}
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return &Error{Method: method, URL: u, Status: resp.StatusCode, Body: string(b)}
	}
	if out == nil || len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// Page is a Spring Data page.
type Page[T any] struct {
	Content       []T  `json:"content"`
	TotalElements int  `json:"totalElements"`
	TotalPages    int  `json:"totalPages"`
	Number        int  `json:"number"`
	Last          bool `json:"last"`
}

func pageQuery(page, size int) string {
	return "?" + url.Values{"page": {strconv.Itoa(page)}, "size": {strconv.Itoa(size)}}.Encode()
}

// ---- offers ----------------------------------------------------------------

// Offer is a search hit or an offer's details. Raw holds the full object.
type Offer struct {
	PublicationID string `json:"publicationId"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	DataCategory  string `json:"dataCategory"`
	Agents        struct {
		Publisher struct {
			Name string `json:"name"`
		} `json:"publisher"`
	} `json:"agents"`
	MDPBrokering *bool `json:"mdpBrokering"`
	ContentData  []struct {
		DataModel      string `json:"dataModel"`
		AccessProtocol string `json:"accessProtocol"`
		MediaType      string `json:"mediaType"`
	} `json:"contentData"`
	Raw json.RawMessage `json:"-"`
}

func (o *Offer) UnmarshalJSON(b []byte) error {
	type plain Offer
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*o = Offer(p)
	o.Raw = append(json.RawMessage(nil), b...)
	return nil
}

func (o Offer) MarshalJSON() ([]byte, error) {
	if o.Raw != nil {
		return o.Raw, nil
	}
	type plain Offer
	return json.Marshal(plain(o))
}

// Publisher returns the offering organisation's name.
func (o *Offer) Publisher() string { return o.Agents.Publisher.Name }

// Category returns the short data category (e.g. FILLING_AND_CHARGING_STATIONS).
func (o *Offer) Category() string { return lastSegment(o.DataCategory) }

// SearchOffers runs the marketplace search. It works without a login.
// Filters are passed through as extra body fields.
func (c *Client) SearchOffers(ctx context.Context, query string, page, size int, filters map[string]any) (*Page[Offer], error) {
	in := map[string]any{"searchString": query}
	for k, v := range filters {
		in[k] = v
	}
	var out struct {
		DataOffers Page[Offer] `json:"dataOffers"`
	}
	if err := c.do(ctx, http.MethodPost, c.svc(svcMetadata, 2, "offers/search")+pageQuery(page, size), false, in, &out); err != nil {
		return nil, err
	}
	return &out.DataOffers, nil
}

func (c *Client) GetOffer(ctx context.Context, id string) (*Offer, error) {
	var o Offer
	if err := c.do(ctx, http.MethodGet, c.svc(svcMetadata, 2, "offers/"+url.PathEscape(id)), false, nil, &o); err != nil {
		return nil, err
	}
	return &o, nil
}

// ---- subscriptions (contracts) ---------------------------------------------

// Subscription is a row of the organisation's subscription list.
type Subscription struct {
	ID              json.Number     `json:"id"`
	DataOfferID     json.Number     `json:"dataOfferId"`
	DataOfferTitle  string          `json:"dataOfferTitle"`
	ProviderOrgName string          `json:"providerOrgName"`
	ContractStatus  string          `json:"contractStatus"`
	DeliveryMode    string          `json:"deliveryMode"`
	ValidFrom       string          `json:"validFrom"`
	ValidTo         string          `json:"validTo"`
	Raw             json.RawMessage `json:"-"`
}

func (s *Subscription) UnmarshalJSON(b []byte) error {
	type plain Subscription
	var p plain
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&p); err != nil {
		return err
	}
	*s = Subscription(p)
	s.Raw = append(json.RawMessage(nil), b...)
	return nil
}

func (s Subscription) MarshalJSON() ([]byte, error) {
	if s.Raw != nil {
		return s.Raw, nil
	}
	type plain Subscription
	return json.Marshal(plain(s))
}

// ListSubscriptions returns one page of the organisation's subscriptions.
func (c *Client) ListSubscriptions(ctx context.Context, search string, page, size int) (*Page[Subscription], error) {
	var out Page[Subscription]
	err := c.do(ctx, http.MethodPost, c.svc(svcContracts, 1, "contracts/search")+pageQuery(page, size), true,
		map[string]any{"searchString": search}, &out)
	return &out, err
}

// AllSubscriptions pages through every subscription.
func (c *Client) AllSubscriptions(ctx context.Context, search string) ([]Subscription, error) {
	var all []Subscription
	for page := 0; ; page++ {
		p, err := c.ListSubscriptions(ctx, search, page, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, p.Content...)
		if p.Last || len(p.Content) == 0 || page+1 >= p.TotalPages {
			return all, nil
		}
	}
}

// SubscriptionWithOffer is a subscription with its offer.
type SubscriptionWithOffer struct {
	ContractAgreement json.RawMessage `json:"contractAgreement"`
	DataOffer         Offer           `json:"dataOffer"`
}

func (c *Client) GetSubscription(ctx context.Context, id string) (*SubscriptionWithOffer, error) {
	var out SubscriptionWithOffer
	err := c.do(ctx, http.MethodGet, c.svc(svcContracts, 1, "contracts/"+url.PathEscape(id)+"/with-offer"), true, nil, &out)
	return &out, err
}

// DeliveryConfiguration is a subscription's delivery setting.
type DeliveryConfiguration struct {
	DeliveryMode          string          `json:"deliveryMode"`
	ConsumerEndpointURL   string          `json:"consumerEndpointUrl,omitempty"`
	PushTypeConfiguration json.RawMessage `json:"pushTypeConfiguration,omitempty"`
}

func (c *Client) GetConfiguration(ctx context.Context, id string) (*DeliveryConfiguration, error) {
	var out DeliveryConfiguration
	err := c.do(ctx, http.MethodGet, c.svc(svcContracts, 1, "contracts/"+url.PathEscape(id)+"/configuration"), true, nil, &out)
	return &out, err
}

// PushClientType is one push protocol the portal offers for a data model.
type PushClientType struct {
	AccessProtocol string          `json:"accessProtocol"`
	Raw            json.RawMessage `json:"-"`
}

func (p *PushClientType) UnmarshalJSON(b []byte) error {
	var v struct {
		AccessProtocol string `json:"accessProtocol"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	p.AccessProtocol = v.AccessProtocol
	p.Raw = append(json.RawMessage(nil), b...)
	return nil
}

func (c *Client) PushClientTypes(ctx context.Context, dataModel, accessProtocol, mediaType string) ([]PushClientType, error) {
	q := url.Values{"data-model": {dataModel}, "access-protocol": {accessProtocol}, "media-type": {mediaType}}
	var out []PushClientType
	err := c.do(ctx, http.MethodGet, c.svc(svcContracts, 1, "interface-resolver/push-client-types")+"?"+q.Encode(), true, nil, &out)
	return out, err
}

// SetDelivery changes a subscription to pull, or to push to endpoint using
// pushType (one of PushClientTypes). relevantToMDVPBefG is kept as it was.
func (c *Client) SetDelivery(ctx context.Context, id string, relevantToMDVPBefG bool, mode string, endpoint string, pushType json.RawMessage) error {
	dc := map[string]any{"deliveryMode": mode}
	if mode == "PUSH" {
		dc["consumerEndpointUrl"] = endpoint
		dc["pushTypeConfiguration"] = pushType
	}
	in := map[string]any{"relevantToMDVPBefG": relevantToMDVPBefG, "deliveryConfiguration": dc}
	return c.do(ctx, http.MethodPut, c.svc(svcContracts, 1, "contracts/"+url.PathEscape(id)+"/contract-details"), true, in, nil)
}

// Subscribe requests a subscription to an offer. Offers that need the
// provider's approval start as REQUESTED. Subscribing accepts the offer's
// licence terms, as the web app's dialog does.
func (c *Client) Subscribe(ctx context.Context, offerID string) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.do(ctx, http.MethodPost, c.svc(svcContracts, 1, "contracts"), true,
		map[string]any{"dataOfferId": offerID, "relevantToMDVPBefG": false}, &out)
	return out, err
}

// Unsubscribe deletes a subscription.
func (c *Client) Unsubscribe(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, c.svc(svcContracts, 1, "contracts/"+url.PathEscape(id)), true, nil, nil)
}

// CurrentUser returns the logged-in user's profile.
func (c *Client) CurrentUser(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.do(ctx, http.MethodGet, c.svc(svcUsers, 1, "users/current"), true, nil, &out)
	return out, err
}

func lastSegment(s string) string {
	if i := strings.LastIndexAny(s, "#/"); i >= 0 {
		return s[i+1:]
	}
	return s
}
