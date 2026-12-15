# evil club auth

Who's who at evilclub.org: login by email link, sessions, devices, API tokens and the member list. Every other app learns the visitor from auth through Caddy, as two headers, and never sees a cookie or an email.

```bash
DEMO=1 go run .    # http://localhost:8080/login: no email, the link shows on the page
```

In DEMO, log in as `admin@example.com` for the admin pages, or as any new address to pick a handle. A few made-up members are there to try things on.

## How login works

1. You type your email. Auth emails a link that works **once, for 20 minutes**.
2. Opening the link shows "log in as …?" and waits for **`$ confirm-login`**. Mail scanners open links on their own, so opening one never logs anybody in.
3. The first time, you pick a **handle** (it can't change later). If your email matches an old sign-up, the page greets you by name and suggests one.
4. You get a session that lasts **90 days since you last used it**.

Every secret (session cookie, link, token) is random and only its SHA-256 is stored, so a copy of the database logs nobody in. The cookie is `__Host-evil_session`: HttpOnly, Secure, SameSite=Lax, for this host only.

## Pages

| Path | What |
|---|---|
| `/login`, `/login/link`, `/welcome` | asking for a link, confirming it, picking a handle |
| `/me` | your devices (log any one out), "log in another device" links, API tokens, download your data, delete your account (14 days to change your mind), logout |
| `/admin/members` | everyone, with roles; search, CSV export, make admin, ban (two clicks, undo in the status bar) |
| `/api/me` | `{"handle": "nyx", "role": "member"}` or `null`, for a page's script |
| `/_auth/check` | Caddy's `forward_auth`. Always 200; headers only when someone is logged in |

The other admin pages, and a member's profile and notification pages, are site's. Both apps draw the same menus, so it reads as one place.

## Talking to site

Auth and site call each other over the internal network, never through Caddy (which answers 404 for `/_auth/*` and `/_site/*`). Every call carries `X-Evil-Key: INTERNAL_KEY`; events run members' code, so being on the network isn't enough.

| auth serves | for |
|---|---|
| `GET /_auth/members` | handles, roles, joined, last seen. No emails |
| `GET /_auth/activity?limit=` | auth's side of the admin activity log |
| `POST /_auth/send` | `{"handles", "subject", "text", "link"}`: site decides who and what, auth knows the addresses |

| auth tells site | when |
|---|---|
| `POST /_site/joined` | someone picked a handle; carries a hash of the email, so old sign-up answers can follow without site seeing the address |
| `POST /_site/login` | a device logged in (members can ask for an alert) |
| `POST /_site/gone` | an account was deleted after its 14 days |

Telling site never blocks a visitor: if site is down, logging in still works. The note under the login form comes from site's text, cached for a minute.

A ban logs the member out everywhere and deletes their tokens, in one step.

## For scripts

Make a token on `/me`, then:

```bash
curl -H "Authorization: Bearer evil_…" https://evilclub.org/api/me
```

Caddy checks it like a cookie and strips it before the request reaches an app.

## Settings

| Variable | Default | What |
|---|---|---|
| `SMTP_USER`, `SMTP_PASS` | (required) | the mailbox login links come from |
| `SMTP_HOST`, `SMTP_PORT` | `smtp.purelymail.com`, `465` | 465 is TLS; any other port uses STARTTLS |
| `MAIL_FROM` | `SMTP_USER` | sender address |
| `ADMIN_EMAILS` | | comma-separated; always admins, and the page can't demote or ban them |
| `INTERNAL_KEY` | | shared with site; without it auth works alone (no welcome email, no login note) |
| `SITE_HOOK` | `http://site:8080` | where site listens |
| `SITE_URL` | `https://evilclub.org` | origin for links in emails; `https` turns on the `__Host-` cookie |
| `DATA_DIR` | `data` (`/data` in Docker) | where `auth.db` lives |
| `DEMO` | | `1` = no email, sample members. Never on the server |
| `PORT` | `8080` | |

Auth won't start without SMTP unless `DEMO=1`, so a missing setting can't quietly break login.

## Safety

- **Forged identity:** auth drops any `X-Evil-*` header that arrives with a request, and Caddy drops them before every app.
- **Other sites:** POSTs from another site are refused (Go's `CrossOriginProtection`), on top of the SameSite cookie.
- **Leaving the site:** redirects after login only go to paths on this site.
- **Browser storage:** pages are `no-store`, can't be framed, and send no Referer, since links carry their secret in the URL.
- **Spam and guessing:** 5 links per email and 20 per IP an hour. Tokens are 128 random bits, so guessing isn't a strategy.
- **Who's banned stays private:** a banned address sees the same "check your email" page and simply gets no email.

## Data and backups

One SQLite file, `data/auth.db`: accounts, links, sessions, tokens, activity. Back it up while it runs with:

```bash
sqlite3 data/auth.db "VACUUM INTO 'backup.db'"
```

Expired sessions, old links, and accounts past their 14 days are cleared hourly.

**Importing the old site's people** (once, at cutover; nobody gets an email):

```bash
docker compose run --rm auth import /data/old/submissions.jsonl /data/old/gallery.db
```

## Files

```
main.go      settings, routes, who's visiting, guards
login.go     link → confirm → handle; Caddy's check; /api/me
account.go   /me: devices, tokens, export, leaving
admin.go     members, their CSV; the admin menu both apps share
internal.go  what site may ask (with INTERNAL_KEY), and what auth tells it
store.go     the SQLite schema and every query
mail.go      SMTP over TLS
limit.go     rate limits, client IP, device names
import.go    old sign-ups and gallery accounts; DEMO's sample members
templates/   the pages, on the kit's layout
```
