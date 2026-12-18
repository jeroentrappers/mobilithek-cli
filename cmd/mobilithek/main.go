// Command mobilithek is a command-line client for the Mobilithek, Germany's
// national access point for mobility data (https://mobilithek.info).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jeroentrappers/mobilithek-cli/internal/api"
	"github.com/jeroentrappers/mobilithek-cli/internal/auth"
	"github.com/jeroentrappers/mobilithek-cli/internal/browser"
)

var version = "dev"

const usage = `mobilithek — command-line client for mobilithek.info

Usage:
  mobilithek login [-paste]                log in with your Mobilithek account (browser)
  mobilithek logout                        forget the stored session
  mobilithek whoami                        show the logged-in user

  mobilithek offers search [flags] [query] search the marketplace (no login needed)
  mobilithek offers show <offer-id>        show one offer

  mobilithek subs list [flags]             list your organisation's subscriptions
  mobilithek subs show <sub-id>            show a subscription and its delivery setting
  mobilithek subs push <sub-id> <url|->    deliver by push to url ("-" reads it from stdin)
  mobilithek subs pull <sub-id>            deliver by pull
  mobilithek subscribe [-yes] <offer-id>…  subscribe to offers (accepts their licence)
  mobilithek unsubscribe [-yes] <sub-id>   cancel a subscription

  mobilithek fetch [flags] <sub-id>        download a pull subscription's data (client certificate)

  mobilithek version

Most commands take -json for machine-readable output. Run a command with -h for its flags.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		fmt.Fprintln(os.Stderr, "mobilithek:", err)
		os.Exit(1)
	}
}

type app struct {
	hc     *http.Client
	store  *auth.Store
	client *api.Client
	stdout io.Writer
	stdin  *bufio.Reader
}

func newApp() (*app, error) {
	hc := &http.Client{Timeout: 60 * time.Second}
	store, err := auth.DefaultStore()
	if err != nil {
		return nil, err
	}
	base := api.DefaultBaseURL
	if v := os.Getenv("MOBILITHEK_URL"); v != "" {
		base = v
	}
	return &app{
		hc:    hc,
		store: store,
		client: &api.Client{
			BaseURL:   base,
			HTTP:      hc,
			Tokens:    &auth.Source{Store: store, HTTP: hc},
			UserAgent: "mobilithek-cli/" + version,
		},
		stdout: os.Stdout,
		stdin:  bufio.NewReader(os.Stdin),
	}, nil
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(usage)
		return nil
	}
	a, err := newApp()
	if err != nil {
		return err
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version":
		fmt.Fprintln(a.stdout, version)
		return nil
	case "login":
		return a.login(ctx, rest)
	case "logout":
		return a.logout()
	case "whoami":
		return a.whoami(ctx, rest)
	case "offers", "offer":
		return a.dispatch(ctx, cmd, rest, map[string]func(context.Context, []string) error{
			"search": a.offersSearch, "show": a.offersShow,
		})
	case "subs", "sub", "subscriptions":
		return a.dispatch(ctx, cmd, rest, map[string]func(context.Context, []string) error{
			"list": a.subsList, "ls": a.subsList, "show": a.subsShow, "push": a.subsPush, "pull": a.subsPull,
		})
	case "subscribe":
		return a.subscribe(ctx, rest)
	case "unsubscribe":
		return a.unsubscribe(ctx, rest)
	case "fetch":
		return a.fetch(ctx, rest)
	}
	return fmt.Errorf("unknown command %q (see: mobilithek help)", cmd)
}

func (a *app) dispatch(ctx context.Context, group string, args []string, subs map[string]func(context.Context, []string) error) error {
	names := make([]string, 0, len(subs))
	for k := range subs {
		names = append(names, k)
	}
	sort.Strings(names)
	if len(args) == 0 {
		return fmt.Errorf("%s: missing subcommand (%s)", group, strings.Join(names, ", "))
	}
	f, ok := subs[args[0]]
	if !ok {
		return fmt.Errorf("%s: unknown subcommand %q (%s)", group, args[0], strings.Join(names, ", "))
	}
	return f(ctx, args[1:])
}

func newFlags(name, argsUsage string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: mobilithek %s %s\n", name, argsUsage)
		fs.PrintDefaults()
	}
	return fs
}

// parse parses flags, allowing them after positional arguments too.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func (a *app) printJSON(v any) error {
	enc := json.NewEncoder(a.stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ---- login -------------------------------------------------------------------

func (a *app) login(ctx context.Context, args []string) error {
	fs := newFlags("login", "[-paste]")
	paste := fs.Bool("paste", false, "don't drive a browser: print the login address and paste the final address back")
	noBrowser := fs.Bool("no-browser", false, "with -paste: only print the login address, don't open a browser")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	issuer := auth.DefaultIssuer
	if v := os.Getenv("MOBILITHEK_ISSUER"); v != "" {
		issuer = v
	}
	l, err := auth.NewLogin(issuer)
	if err != nil {
		return err
	}

	var redirect string
	if !*paste {
		redirect, err = a.loginWithBrowser(ctx, l)
		if errors.Is(err, browser.ErrNoBrowser) {
			fmt.Fprintf(os.Stderr, "%v\nFalling back to pasting the address.\n\n", err)
			*paste = true
		} else if err != nil {
			return err
		}
	}
	if *paste {
		redirect, err = a.loginByPaste(l, !*noBrowser)
		if err != nil {
			return err
		}
	}

	code, err := l.CodeFromRedirect(redirect)
	if err != nil {
		return err
	}
	tok, err := l.Exchange(ctx, a.hc, code)
	if err != nil {
		return err
	}
	if err := a.store.Save(tok); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "Logged in. Session stored in %s", a.store.Path)
	if !tok.RefreshExpiry.IsZero() {
		fmt.Fprintf(os.Stderr, " (renewable until %s while in use)", tok.RefreshExpiry.Local().Format("2006-01-02 15:04"))
	}
	fmt.Fprintln(os.Stderr)
	return nil
}

// loginWithBrowser opens a dedicated browser window and captures the
// redirect itself. The window keeps its own profile next to the token file,
// so Mobilithek can remember the sign-in between logins.
func (a *app) loginWithBrowser(ctx context.Context, l *auth.Login) (string, error) {
	path, err := browser.Find()
	if err != nil {
		return "", err
	}
	profile := filepath.Join(filepath.Dir(a.store.Path), "browser-profile")
	fmt.Fprintln(os.Stderr, "Log in to Mobilithek in the browser window that opens; it closes by itself when you're done.")
	return browser.CaptureRedirect(ctx, path, profile, l.AuthURL(), auth.RedirectURI)
}

func (a *app) loginByPaste(l *auth.Login, open bool) (string, error) {
	u := l.AuthURL()
	fmt.Fprintf(os.Stderr, "1. Open this address and log in to Mobilithek:\n\n   %s\n\n", u)
	if open {
		openBrowser(u)
	}
	fmt.Fprintf(os.Stderr, "2. After logging in, the browser shows a \"not found\" error. That is expected:\n")
	fmt.Fprintf(os.Stderr, "   its address (%s?state=…&code=…) holds the login code.\n", auth.RedirectURI)
	fmt.Fprint(os.Stderr, "   Copy the full address from the address bar and paste it here: ")
	line, err := a.stdin.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", fmt.Errorf("no address pasted")
	}
	fmt.Fprintln(os.Stderr)
	return line, nil
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	cmd.Stdout, cmd.Stderr = nil, nil
	_ = cmd.Start()
}

func (a *app) logout() error {
	if err := a.store.Delete(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Logged out.")
	return nil
}

func (a *app) whoami(ctx context.Context, args []string) error {
	fs := newFlags("whoami", "")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	u, err := a.client.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(u)
	}
	name := strings.TrimSpace(fmt.Sprint(str(u, "firstName"), " ", str(u, "lastName")))
	org := str(u, "organisationName")
	if org == "" {
		if o, ok := u["organisation"].(map[string]any); ok {
			org = str(o, "name")
		}
	}
	fmt.Fprintf(a.stdout, "%s <%s>", name, str(u, "email"))
	if org != "" {
		fmt.Fprintf(a.stdout, " — %s", org)
	}
	fmt.Fprintln(a.stdout)
	return nil
}

// ---- offers ------------------------------------------------------------------

func (a *app) offersSearch(ctx context.Context, args []string) error {
	fs := newFlags("offers search", "[query]")
	n := fs.Int("n", 25, "number of results (0 = all)")
	category := fs.String("category", "", "only offers whose data category contains this (e.g. CHARGING)")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	query := strings.Join(pos, " ")
	var hits []api.Offer
	for page := 0; ; page++ {
		p, err := a.client.SearchOffers(ctx, query, page, 100, nil)
		if err != nil {
			return err
		}
		for _, o := range p.Content {
			if *category != "" && !strings.Contains(strings.ToUpper(o.DataCategory), strings.ToUpper(*category)) {
				continue
			}
			hits = append(hits, o)
		}
		if (*n > 0 && len(hits) >= *n) || p.Last || len(p.Content) == 0 {
			break
		}
	}
	if *n > 0 && len(hits) > *n {
		hits = hits[:*n]
	}
	if *asJSON {
		return a.printJSON(hits)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "OFFER ID\tTITLE\tPUBLISHER")
	for _, o := range hits {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", o.PublicationID, clip(o.Title, 70), clip(o.Publisher(), 40))
	}
	return tw.Flush()
}

func (a *app) offersShow(ctx context.Context, args []string) error {
	fs := newFlags("offers show", "<offer-id>")
	asJSON := fs.Bool("json", false, "print JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		fs.Usage()
		return flag.ErrHelp
	}
	o, err := a.client.GetOffer(ctx, pos[0])
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(o)
	}
	fmt.Fprintf(a.stdout, "%s\n  id:        %s\n  publisher: %s\n  category:  %s\n", o.Title, o.PublicationID, o.Publisher(), o.Category())
	if o.MDPBrokering != nil {
		fmt.Fprintf(a.stdout, "  brokered:  %v\n", *o.MDPBrokering)
	}
	for _, cd := range o.ContentData {
		fmt.Fprintf(a.stdout, "  content:   %s / %s / %s\n", lastSegment(cd.DataModel), lastSegment(cd.AccessProtocol), lastSegment(cd.MediaType))
	}
	if o.Description != "" {
		fmt.Fprintf(a.stdout, "\n%s\n", o.Description)
	}
	fmt.Fprintf(a.stdout, "\nhttps://mobilithek.info/offers/%s\n", o.PublicationID)
	return nil
}

// ---- subscriptions -------------------------------------------------------------

func (a *app) subsList(ctx context.Context, args []string) error {
	fs := newFlags("subs list", "")
	status := fs.String("status", "", "only this status, e.g. ACTIVE or REQUESTED")
	search := fs.String("search", "", "filter by text, as in the portal's search box")
	asJSON := fs.Bool("json", false, "print JSON")
	if _, err := parse(fs, args); err != nil {
		return err
	}
	subs, err := a.client.AllSubscriptions(ctx, *search)
	if err != nil {
		return err
	}
	if *status != "" {
		kept := subs[:0]
		for _, s := range subs {
			if strings.EqualFold(s.ContractStatus, *status) {
				kept = append(kept, s)
			}
		}
		subs = kept
	}
	if *asJSON {
		return a.printJSON(subs)
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SUBSCRIPTION ID\tSTATUS\tDELIVERY\tTITLE\tPROVIDER")
	for _, s := range subs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.ID, s.ContractStatus, s.DeliveryMode, clip(s.DataOfferTitle, 60), clip(s.ProviderOrgName, 35))
	}
	return tw.Flush()
}

func (a *app) subsShow(ctx context.Context, args []string) error {
	fs := newFlags("subs show", "<sub-id>")
	asJSON := fs.Bool("json", false, "print JSON")
	secrets := fs.Bool("show-secrets", false, "print the push address unredacted")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		fs.Usage()
		return flag.ErrHelp
	}
	s, err := a.client.GetSubscription(ctx, pos[0])
	if err != nil {
		return err
	}
	var cfg *api.DeliveryConfiguration
	if s.DataOffer.MDPBrokering == nil || *s.DataOffer.MDPBrokering {
		cfg, err = a.client.GetConfiguration(ctx, pos[0])
		if err != nil {
			return err
		}
	}
	if *asJSON {
		out := map[string]any{"contractAgreement": s.ContractAgreement, "dataOffer": s.DataOffer}
		if cfg != nil {
			c := *cfg
			if !*secrets {
				c.ConsumerEndpointURL = redactURL(c.ConsumerEndpointURL)
			}
			out["configuration"] = c
		}
		return a.printJSON(out)
	}
	var ca map[string]any
	_ = json.Unmarshal(s.ContractAgreement, &ca)
	fmt.Fprintf(a.stdout, "%s\n  subscription: %s\n  offer:        %s\n  provider:     %s\n  status:       %s\n",
		s.DataOffer.Title, pos[0], s.DataOffer.PublicationID, s.DataOffer.Publisher(), firstStr(ca, "contractStatus", "status"))
	if v := firstStr(ca, "validFrom"); v != "" {
		fmt.Fprintf(a.stdout, "  valid:        %s – %s\n", v, firstStr(ca, "validTo"))
	}
	if cfg != nil {
		fmt.Fprintf(a.stdout, "  delivery:     %s\n", cfg.DeliveryMode)
		if cfg.ConsumerEndpointURL != "" {
			u := cfg.ConsumerEndpointURL
			if !*secrets {
				u = redactURL(u)
			}
			fmt.Fprintf(a.stdout, "  push to:      %s\n", u)
		}
	}
	fmt.Fprintf(a.stdout, "\nhttps://mobilithek.info/organisation/subscriptions/%s\n", pos[0])
	return nil
}

func (a *app) subsPush(ctx context.Context, args []string) error {
	fs := newFlags("subs push", "<sub-id> <url|->")
	protocol := fs.String("protocol", "", "push protocol (default: the portal's first choice for this data model)")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		fs.Usage()
		return flag.ErrHelp
	}
	id, endpoint := pos[0], pos[1]
	if endpoint == "-" {
		line, err := a.stdin.ReadString('\n')
		if err != nil && line == "" {
			return fmt.Errorf("reading push address from stdin: %w", err)
		}
		endpoint = strings.TrimSpace(line)
	}
	if u, err := url.Parse(endpoint); err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("push address must be an https URL")
	}
	s, err := a.client.GetSubscription(ctx, id)
	if err != nil {
		return err
	}
	if len(s.DataOffer.ContentData) == 0 {
		return fmt.Errorf("offer %s has no content data description", s.DataOffer.PublicationID)
	}
	cd := s.DataOffer.ContentData[0]
	types, err := a.client.PushClientTypes(ctx, cd.DataModel, cd.AccessProtocol, cd.MediaType)
	if err != nil {
		return err
	}
	if len(types) == 0 {
		return fmt.Errorf("the portal offers no push protocol for this subscription")
	}
	pick := types[0]
	if *protocol != "" {
		found := false
		var names []string
		for _, t := range types {
			names = append(names, lastSegment(t.AccessProtocol))
			if strings.EqualFold(lastSegment(t.AccessProtocol), *protocol) || strings.EqualFold(t.AccessProtocol, *protocol) {
				pick, found = t, true
			}
		}
		if !found {
			return fmt.Errorf("protocol %q not offered; choose one of: %s", *protocol, strings.Join(names, ", "))
		}
	}
	if err := a.client.SetDelivery(ctx, id, mdvRelevant(s), "PUSH", endpoint, pick.Raw); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s: push to %s (%s)\n", s.DataOffer.Title, redactURL(endpoint), lastSegment(pick.AccessProtocol))
	return nil
}

func (a *app) subsPull(ctx context.Context, args []string) error {
	fs := newFlags("subs pull", "<sub-id>")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		fs.Usage()
		return flag.ErrHelp
	}
	s, err := a.client.GetSubscription(ctx, pos[0])
	if err != nil {
		return err
	}
	if err := a.client.SetDelivery(ctx, pos[0], mdvRelevant(s), "PULL", "", nil); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s: pull\n", s.DataOffer.Title)
	return nil
}

func mdvRelevant(s *api.SubscriptionWithOffer) bool {
	var ca struct {
		Relevant bool `json:"relevantToMDVPBefG"`
	}
	_ = json.Unmarshal(s.ContractAgreement, &ca)
	return ca.Relevant
}

func (a *app) subscribe(ctx context.Context, args []string) error {
	fs := newFlags("subscribe", "[-yes] <offer-id>…")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	asJSON := fs.Bool("json", false, "print the created subscriptions as JSON")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		fs.Usage()
		return flag.ErrHelp
	}
	var created []json.RawMessage
	var failed int
	for _, id := range pos {
		o, err := a.client.GetOffer(ctx, id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", id, err)
			failed++
			continue
		}
		if !*yes && !a.confirm(fmt.Sprintf("Subscribe to %q (%s) and accept its licence?", o.Title, o.Publisher())) {
			fmt.Fprintf(os.Stderr, "%s: skipped\n", id)
			continue
		}
		res, err := a.client.Subscribe(ctx, id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", id, err)
			failed++
			continue
		}
		created = append(created, res)
		if !*asJSON {
			var r map[string]any
			_ = json.Unmarshal(res, &r)
			fmt.Fprintf(a.stdout, "%s: subscription %s %s\n", o.Title, firstStr(r, "id"), firstStr(r, "contractStatus", "status"))
		}
	}
	if *asJSON {
		if err := a.printJSON(created); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d failed", failed, len(pos))
	}
	return nil
}

func (a *app) unsubscribe(ctx context.Context, args []string) error {
	fs := newFlags("unsubscribe", "[-yes] <sub-id>")
	yes := fs.Bool("yes", false, "don't ask for confirmation")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		fs.Usage()
		return flag.ErrHelp
	}
	s, err := a.client.GetSubscription(ctx, pos[0])
	if err != nil {
		return err
	}
	if !*yes && !a.confirm(fmt.Sprintf("Cancel subscription %s to %q? This cannot be undone.", pos[0], s.DataOffer.Title)) {
		return nil
	}
	if err := a.client.Unsubscribe(ctx, pos[0]); err != nil {
		return err
	}
	fmt.Fprintf(a.stdout, "%s: unsubscribed\n", s.DataOffer.Title)
	return nil
}

func (a *app) confirm(q string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", q)
	line, _ := a.stdin.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes", "j", "ja":
		return true
	}
	return false
}

// ---- fetch ---------------------------------------------------------------------

func (a *app) fetch(ctx context.Context, args []string) error {
	fs := newFlags("fetch", "[flags] <sub-id>")
	cert := fs.String("cert", os.Getenv("MOBILITHEK_CERT"), "client certificate, PEM ($MOBILITHEK_CERT)")
	key := fs.String("key", os.Getenv("MOBILITHEK_KEY"), "client key, PEM ($MOBILITHEK_KEY)")
	out := fs.String("o", "", "write to this file instead of stdout")
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		fs.Usage()
		return flag.ErrHelp
	}
	if *cert == "" || *key == "" {
		return fmt.Errorf("fetch needs -cert and -key (your organisation's Mobilithek machine certificate)")
	}
	m, err := api.NewM2M(*cert, *key)
	if err != nil {
		return err
	}
	if v := os.Getenv("MOBILITHEK_M2M_URL"); v != "" {
		m.BaseURL = v
	}
	var w io.Writer = a.stdout
	var f *os.File
	if *out != "" {
		f, err = os.Create(*out)
		if err != nil {
			return err
		}
		w = f
	}
	n, err := m.Pull(ctx, pos[0], w)
	if f != nil {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(*out)
		}
	}
	if err != nil {
		return err
	}
	if *out != "" {
		fmt.Fprintf(os.Stderr, "%s: %d bytes\n", *out, n)
	}
	return nil
}

// ---- helpers -------------------------------------------------------------------

func str(m map[string]any, k string) string {
	if v, ok := m[k]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v := str(m, k); v != "" {
			return v
		}
	}
	return ""
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func lastSegment(s string) string {
	if i := strings.LastIndexAny(s, "#/"); i >= 0 {
		return s[i+1:]
	}
	return s
}

// redactURL hides query values and userinfo, which often carry credentials.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || s == "" {
		return s
	}
	hadUser := u.User != nil
	u.User = nil
	q := u.Query()
	for k := range q {
		q.Set(k, "***")
	}
	u.RawQuery = strings.ReplaceAll(q.Encode(), "%2A%2A%2A", "***")
	out := u.String()
	if hadUser {
		out = strings.Replace(out, "://", "://***@", 1)
	}
	return out
}
