# mobilithek-cli

A command-line client for the [Mobilithek](https://mobilithek.info), Germany's
national access point for mobility data. It does from a terminal what you would
otherwise click through in the portal: find offers, subscribe, see which
subscriptions the provider has approved, switch delivery between pull and push,
and download pull subscriptions with your organisation's machine certificate.

It is an unofficial tool. It uses the same endpoints as the mobilithek.info web
app, which are not a documented, stable API and may change without notice.

## Install

```sh
go install github.com/jeroentrappers/mobilithek-cli/cmd/mobilithek@latest
```

Or build from a checkout with `go build -o mobilithek ./cmd/mobilithek`. It has
no dependencies beyond the Go standard library.

## Log in

```sh
mobilithek login
```

This opens a browser window on the normal Mobilithek login page. Log in, and
the window closes by itself; the CLI never sees your password.

The portal does not allow device-code login or redirects to localhost, so the
CLI starts Chrome (or Chromium, Edge, Brave) with a debugging port on
127.0.0.1 and catches the final redirect itself. The window uses its own
profile next to the session file, so Mobilithek can remember your sign-in
between logins. Set `MOBILITHEK_BROWSER` to choose the browser.

Without a Chrome-family browser, or over SSH, use `mobilithek login -paste`:
open the printed address anywhere, log in, and paste back the address the
browser ends up on (`https://mobilithek.info/auth/realms/MDP/cli-callback?...`,
which shows a "not found" error — that is expected).

The session is stored in `~/.config/mobilithek/token.json` (mode 0600;
override with `MOBILITHEK_TOKEN_FILE`) and renewed automatically while it is
in use, within the limits Mobilithek sets for web sessions.
`mobilithek logout` removes it.

## Use

Searching the marketplace needs no login:

```sh
mobilithek offers search AFIR-recharging-dyn
mobilithek offers search -category CHARGING -n 0 Ladepunkte   # -n 0: all hits
mobilithek offers show 1060218026031869952
```

Subscriptions (needs login):

```sh
mobilithek whoami
mobilithek subs list                     # all of your organisation's subscriptions
mobilithek subs list -status REQUESTED   # still waiting for the provider's approval
mobilithek subs show <subscription-id>

mobilithek subscribe 1060218026031869952 1060215716988231680   # asks before each; -yes to skip
mobilithek unsubscribe <subscription-id>
```

Subscribing accepts the offer's licence terms, as the portal's Subscribe dialog
does, so the CLI asks for confirmation per offer unless you pass `-yes`.

Delivery mode:

```sh
mobilithek subs pull <subscription-id>
mobilithek subs push <subscription-id> https://example.org/mobilithek/push
echo "$PUSH_URL" | mobilithek subs push <subscription-id> -    # keep a URL with a token out of shell history
```

The push protocol defaults to the portal's first choice for the offer's data
model; pass `-protocol` to choose another. Push addresses are shown with query
values redacted unless you pass `-show-secrets`.

Downloading a pull subscription over the machine-to-machine interface:

```sh
mobilithek fetch -cert mob-cert.pem -key mob-key.pem -o data.json <subscription-id>
```

`MOBILITHEK_CERT` and `MOBILITHEK_KEY` can replace the flags. Gzipped payloads
are decompressed. A subscription whose publisher has not published anything
yet returns HTTP 204, which the CLI reports as an error.

Every listing command takes `-json` for scripting, e.g.

```sh
mobilithek subs list -status ACTIVE -json | jq -r '.[] | [.id, .dataOfferTitle] | @tsv'
```

## Licence

MIT
