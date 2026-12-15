package main

import (
	"encoding/json"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	kitmail "github.com/evilclub-org/kit/mail"
	"github.com/evilclub-org/kit/ui"
)

// check answers Caddy's forward_auth on every request to every app. It always says 200:
// no headers means anonymous, so public pages stay public. Scripts may send an API token.
func (a *app) check(w http.ResponseWriter, r *http.Request) {
	if u := a.caller(r); u != nil && u.Handle != "" {
		w.Header().Set(evil.HeaderHandle, u.Handle)
		w.Header().Set(evil.HeaderRole, a.role(u))
	}
}

// caller is the visitor by session cookie, or by "Authorization: Bearer evil_…".
func (a *app) caller(r *http.Request) *user {
	if u, _ := a.visitor(r); u != nil {
		return u
	}
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(tok, "evil_") {
		return nil
	}
	u, err := a.db.tokenUser(tok)
	if err != nil {
		log.Printf("token: %v", err)
	}
	return u
}

// apiMe tells a page's script who is logged in: {"handle": "nyx", "role": "member"} or null.
func (a *app) apiMe(w http.ResponseWriter, r *http.Request) {
	var me any
	if u := a.caller(r); u != nil && u.Handle != "" {
		me = map[string]string{"handle": u.Handle, "role": a.role(u)}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(me)
}

// ---- asking for a link

type loginData struct {
	Email ui.Field
	Next  string
	Demo  bool
	Note  string // from site text
}

func (a *app) loginPage(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if u, _ := a.visitor(r); u != nil {
		back(w, r, next)
		return
	}
	a.showLogin(w, r, http.StatusOK, "", "", next)
}

func (a *app) showLogin(w http.ResponseWriter, r *http.Request, code int, email, problem, next string) {
	a.render(w, r, code, "login", nil, ui.Page{Title: "log in · evil club", Path: "~/login", Width: "narrow",
		Data: loginData{Next: next, Demo: a.demo, Note: a.loginNote(), Email: ui.Field{
			Name: "email", Type: "email", Value: email, Err: problem, Required: true,
			Autocomplete: "email", Placeholder: "you@example.com",
			Hint: "No password. We email you a link that logs you in.",
		}}})
}

func (a *app) sendLink(w http.ResponseWriter, r *http.Request) {
	email, next := strings.TrimSpace(r.FormValue("email")), safeNext(r.FormValue("next"))
	if !validEmail(email) {
		a.showLogin(w, r, http.StatusBadRequest, email, "That doesn't look like an email address.", next)
		return
	}
	if wait := a.limit.take(time.Now(),
		rule{"email:" + strings.ToLower(email), 5, time.Hour},
		rule{"ip:" + clientIP(r), 20, time.Hour},
	); wait > 0 {
		a.showLogin(w, r, http.StatusTooManyRequests, email,
			"That's a lot of links. Try again in "+minutes(wait)+".", next)
		return
	}

	data := struct{ Email, Link string }{Email: email}
	u, err := a.db.userByEmail(email)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	// A banned address gets the same page but no email, so the page never tells who is banned.
	if u == nil || u.Banned.IsZero() {
		tok, err := a.db.newLink(email, 0, next, linkLife)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		link := a.site + "/login/link?t=" + tok
		if err := a.send(email, loginMail(email, deviceName(r.UserAgent()), link)); err != nil {
			log.Printf("mail: %v", err)
			a.showLogin(w, r, http.StatusBadGateway, email,
				"The email didn't go out. Try again in a minute; if it keeps failing, tell an admin.", next)
			return
		}
		if a.demo {
			data.Link = link
		}
	}
	a.render(w, r, http.StatusOK, "sent", nil, ui.Page{Title: "check your email · evil club", Path: "~/login",
		Width: "narrow", Data: data})
}

func loginMail(email, device, link string) kitmail.Message {
	return kitmail.Message{
		Subject: "log in to evil club",
		Paras:   []string{"Someone asked to log in to evil club as " + email + ", from " + device + ". If that was you, press the button."},
		Button:  &kitmail.Button{Text: "confirm-login", URL: link},
		Footer:  "The link works once, for 20 minutes. If it wasn't you, ignore this email: nothing happens until someone presses the button.",
	}
}

// ---- using the link

type linkData struct {
	Token string
	As    string // "you@example.com", or "@nyx" for another-device links
	Why   string // why the link no longer works; "" when it does
}

// linkPage shows "log in as …?" and waits for the press. Mail scanners open links on their own,
// so opening one must never log anybody in.
func (a *app) linkPage(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("t")
	l, err := a.db.peekLink(tok)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := linkData{Token: tok, Why: a.linkProblem(l)}
	if d.Why == "" {
		d.As = l.Email
		if l.UserID != 0 {
			if u, _ := a.db.userByID(l.UserID); u != nil {
				d.As = "@" + u.Handle
			}
		}
	}
	a.showLink(w, r, d)
}

func (a *app) linkProblem(l *link) string {
	switch {
	case l == nil:
		return "missing"
	case !l.Used.IsZero():
		return "used"
	case !a.db.now().Before(l.Expires):
		return "expired"
	}
	return ""
}

func (a *app) showLink(w http.ResponseWriter, r *http.Request, d linkData) {
	code := map[string]int{"": 200, "missing": 404, "used": 410, "expired": 410, "banned": 403}[d.Why]
	a.render(w, r, code, "link", nil, ui.Page{Title: "log in · evil club", Path: "~/login", Width: "narrow", Data: d})
}

func (a *app) useLink(w http.ResponseWriter, r *http.Request) {
	tok := r.FormValue("t")
	l, err := a.db.useLink(tok)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if l == nil { // already used or run out: say which
		old, _ := a.db.peekLink(tok)
		a.showLink(w, r, linkData{Why: a.linkProblem(old)})
		return
	}

	var u *user
	if l.UserID != 0 {
		u, err = a.db.userByID(l.UserID)
	} else {
		u, err = a.db.account(l.Email)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if u == nil {
		a.showLink(w, r, linkData{Why: "missing"})
		return
	}
	if !u.Banned.IsZero() {
		a.showLink(w, r, linkData{Why: "banned"})
		return
	}

	// A browser holds one session: an older one here ends, so nothing is left behind.
	if old, sid := a.visitor(r); old != nil {
		a.db.endSession(old.ID, sid)
	}
	device := deviceName(r.UserAgent())
	sess, err := a.db.newSession(u.ID, device)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.setCookie(w, sess)
	if u.Handle == "" {
		back(w, r, "/welcome?next="+url.QueryEscape(l.Next))
		return
	}
	a.db.log("@" + u.Handle + " logged in on " + device)
	a.tell("/_site/login", map[string]string{"handle": u.Handle, "device": device})
	back(w, r, l.Next)
}

func (a *app) setCookie(w http.ResponseWriter, value string) {
	age := 400 * 24 * 60 * 60 // the most browsers keep; the server's 90 days unused is what counts
	if value == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: a.cookie, Value: value, Path: "/", MaxAge: age,
		HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteLaxMode})
}

func (a *app) logout(w http.ResponseWriter, r *http.Request) {
	if u, sid := a.visitor(r); u != nil {
		a.db.endSession(u.ID, sid)
	}
	a.setCookie(w, "")
	back(w, r, "/")
}

// ---- first login: pick a handle

type welcomeData struct {
	Handle ui.Field
	Next   string
	Name   string    // from an old sign-up
	Since  time.Time // when they signed up before
}

func (a *app) welcomePage(w http.ResponseWriter, r *http.Request, u *user, _ int64) {
	next := safeNext(r.URL.Query().Get("next"))
	if u.Handle != "" {
		back(w, r, next)
		return
	}
	a.showWelcome(w, r, http.StatusOK, u, suggest(u), "", next)
}

func (a *app) showWelcome(w http.ResponseWriter, r *http.Request, code int, u *user, handle, problem, next string) {
	d := welcomeData{Next: next, Handle: ui.Field{
		Name: "handle", Value: handle, Err: problem, Required: true, Autocomplete: "username",
		Hint: "2 to 20 lowercase letters, digits or dashes. It's how the club knows you, and it can't be changed later.",
	}}
	if u.Source != "" {
		d.Name, d.Since = u.Name, u.Joined
	}
	a.render(w, r, code, "welcome", nil, ui.Page{Title: "welcome · evil club", Path: "~/welcome", Width: "narrow", Data: d})
}

func (a *app) pickHandle(w http.ResponseWriter, r *http.Request, u *user, _ int64) {
	next := safeNext(r.FormValue("next"))
	if u.Handle != "" {
		back(w, r, next)
		return
	}
	handle := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(r.FormValue("handle"), "@")))
	problem := handleProblem(handle)
	if problem == "" {
		if free, err := a.db.handleFree(handle); err != nil {
			a.fail(w, r, err)
			return
		} else if !free {
			problem = "@" + handle + " is taken."
		}
	}
	if problem == "" {
		if err := a.db.setHandle(u.ID, handle); err == errTaken {
			problem = "@" + handle + " was just taken."
		} else if err != nil {
			a.fail(w, r, err)
			return
		}
	}
	if problem != "" {
		a.showWelcome(w, r, http.StatusBadRequest, u, handle, problem, next)
		return
	}
	a.db.log("@" + handle + " joined")
	a.tell("/_site/joined", map[string]string{"handle": handle, "email_hash": emailHash(u.Email)})
	if next == "/" {
		next = "/events"
	}
	back(w, r, "/hello?next="+url.QueryEscape(next)) // site's three optional questions, then on
}

// ---- rules

var handleRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])$`)

// reserved handles would look official, or collide with paths.
var reserved = map[string]bool{}

func init() {
	for _, h := range strings.Fields(`admin admins administrator root staff mod mods moderator
		system support help security abuse postmaster webmaster noreply no-reply
		evil evilclub evil-club club axolotl me login logout welcome api events members
		settings anonymous nobody null undefined you everyone`) {
		reserved[h] = true
	}
}

func handleProblem(h string) string {
	switch {
	case !handleRE.MatchString(h) || strings.Contains(h, "--"):
		return "Use 2 to 20 lowercase letters, digits or dashes, starting and ending with a letter or digit."
	case reserved[h]:
		return "@" + h + " is reserved."
	}
	return ""
}

// suggest offers a first handle: from an old sign-up's name, else the email's first part.
func suggest(u *user) string {
	base := u.Email[:strings.IndexByte(u.Email, '@')]
	if f := strings.Fields(u.Name); len(f) > 0 {
		base = f[0]
	}
	var b strings.Builder
	for _, c := range strings.ToLower(base) {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	s := b.String()
	if len(s) > 20 {
		s = s[:20]
	}
	if handleProblem(s) != "" {
		return ""
	}
	return s
}

func validEmail(s string) bool {
	if len(s) > 254 {
		return false
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" {
		return false // a bare address only, no "Name <x@y>"
	}
	at := strings.LastIndexByte(s, '@')
	return at > 0 && strings.Contains(s[at:], ".")
}

// safeNext keeps redirects on this site: a path, never "//other.site" or a full URL.
func safeNext(next string) string {
	u, err := url.Parse(next)
	if err != nil || next == "" || next[0] != '/' || u.Host != "" || u.Scheme != "" ||
		strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/login") ||
		strings.ContainsFunc(next, func(c rune) bool { return c < ' ' || c == '\\' || c == 0x7f }) {
		return "/"
	}
	return next
}
