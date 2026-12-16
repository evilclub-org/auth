// Command auth owns evil club identity: login by email link, sessions, devices, API tokens and
// the member list. Caddy asks it who each visitor is (GET /_auth/check) and hands the answer to
// every other app as X-Evil-Handle and X-Evil-Role, so no other app sees a cookie or an email.
package main

import (
	"embed"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/mail"
	"github.com/evilclub-org/kit/ui"
)

//go:embed all:templates
var pages embed.FS

type app struct {
	db     *store
	ui     *ui.Site
	site   string          // public origin; email links start with it
	admins map[string]bool // ADMIN_EMAILS, lowercased: always admins, whatever the database says
	send   func(to string, m mail.Message) error
	mailer func(to string, m mail.Message, extra [][2]string, pics []pic) error // letters
	sleep  func(time.Duration)                                                  // between letters; tests skip it
	demo   bool                                                                 // no email: the link shows on the page instead
	limit  *limiter
	cookie string // "__Host-evil_session" over https, which also forces Secure and Path=/
	secure bool
	key    string // INTERNAL_KEY, shared with site
	hook   string // where site listens for "someone joined", "someone logged in"

	sendingMu sync.Mutex
	sending   map[int64]bool // letters being sent right now

	noteMu sync.Mutex // the login page's note, from site (see loginNote)
	note   string
	noteAt time.Time
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "import" {
		db, err := openStore(filepath.Join(evil.Env("DATA_DIR", "data"), "auth.db"))
		if err == nil {
			err = importUsers(db, os.Args[2:])
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}
	a, err := newApp()
	if err != nil {
		log.Fatal(err)
	}
	go a.upkeep()
	evil.Run(a.routes())
}

func newApp() (*app, error) {
	demo := evil.Env("DEMO", "") == "1"
	site := evil.Env("SITE_URL", "https://evilclub.org")
	if demo {
		site = evil.Env("SITE_URL", "http://localhost:"+evil.Env("PORT", "8080"))
	}
	site = strings.TrimSuffix(site, "/")
	if u, err := url.Parse(site); err != nil || u.Host == "" || u.Path != "" {
		return nil, fmt.Errorf("SITE_URL must be an origin like https://evilclub.org, not %q", site)
	}

	dir := evil.Env("DATA_DIR", "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := openStore(filepath.Join(dir, "auth.db"))
	if err != nil {
		return nil, err
	}

	a := &app{db: db, site: site, demo: demo, limit: newLimiter(), admins: map[string]bool{},
		sending: map[int64]bool{}, sleep: time.Sleep}
	for _, e := range strings.Split(evil.Env("ADMIN_EMAILS", ""), ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			a.admins[e] = true
		}
	}
	a.key = evil.Env("INTERNAL_KEY", "")
	a.hook = strings.TrimSuffix(evil.Env("SITE_HOOK", "http://site:8080"), "/")
	a.secure = strings.HasPrefix(site, "https://")
	a.cookie = "evil_session"
	if a.secure {
		a.cookie = "__Host-evil_session"
	}

	switch m := smtpFromEnv(); {
	case demo:
		a.send = func(string, mail.Message) error { return nil }
		a.mailer = func(to string, m mail.Message, _ [][2]string, _ []pic) error {
			log.Printf("demo letter %q to a %d-character address", m.Subject, len(to))
			return nil
		}
		if len(a.admins) == 0 {
			a.admins["admin@example.com"] = true
		}
	case m.user == "" || m.pass == "":
		return nil, fmt.Errorf("set SMTP_USER and SMTP_PASS so login links can be emailed, or DEMO=1 to try it out")
	default:
		a.send = m.send
		a.mailer = m.sendWith
	}

	a.ui, err = ui.New(ui.Config{Kit: "/_kit/auth", SiteURL: site}, pages, "templates/*.html")
	return a, err
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	a.ui.Mount(mux)

	// for Caddy and other apps; never routed from outside
	mux.HandleFunc("GET /_auth/check", a.check)
	mux.HandleFunc("GET /api/me", a.apiMe)
	mux.HandleFunc("GET /_auth/members", a.internal(a.internalMembers))
	mux.HandleFunc("GET /_auth/activity", a.internal(a.internalActivity))
	mux.HandleFunc("POST /_auth/send", a.internal(a.internalSend))

	mux.HandleFunc("GET /login", a.loginPage)
	mux.HandleFunc("POST /login", a.sendLink)
	mux.HandleFunc("GET /login/link", a.linkPage)
	mux.HandleFunc("POST /login/link", a.useLink)
	mux.HandleFunc("POST /logout", a.logout)
	mux.HandleFunc("GET /welcome", a.signedIn(a.welcomePage))
	mux.HandleFunc("POST /welcome", a.signedIn(a.pickHandle))

	mux.HandleFunc("GET /me", a.member(a.mePage))
	mux.HandleFunc("POST /me/devices/link", a.member(a.deviceLink))
	mux.HandleFunc("POST /me/devices/{id}/logout", a.member(a.endDevice))
	mux.HandleFunc("POST /me/tokens", a.member(a.addToken))
	mux.HandleFunc("POST /me/tokens/{id}/delete", a.member(a.dropToken))
	mux.HandleFunc("GET /me/export", a.member(a.export))
	mux.HandleFunc("POST /me/leave", a.member(a.leave))
	mux.HandleFunc("POST /me/stay", a.member(a.stay))

	mux.HandleFunc("GET /admin/members", a.admin(a.membersPage))
	mux.HandleFunc("GET /admin/members.csv", a.admin(a.membersCSV))
	mux.HandleFunc("POST /admin/members/{id}/{do}", a.admin(a.memberDo))

	mux.HandleFunc("GET /admin/letters", a.admin(a.lettersPage))
	mux.HandleFunc("POST /admin/letters", a.admin(a.addLetter))
	mux.HandleFunc("GET /admin/letters/{id}", a.admin(a.letterPage))
	mux.HandleFunc("POST /admin/letters/{id}", a.admin(a.saveLetter))
	mux.HandleFunc("POST /admin/letters/{id}/delete", a.admin(a.dropLetter))
	mux.HandleFunc("GET /admin/letters/{id}/preview", a.admin(a.previewLetter))
	mux.HandleFunc("POST /admin/letters/{id}/pics", a.admin(a.addPic))
	mux.HandleFunc("GET /admin/letters/{id}/pics/{name}", a.admin(a.showPic))
	mux.HandleFunc("POST /admin/letters/{id}/pics/{name}/delete", a.admin(a.dropPic))
	mux.HandleFunc("POST /admin/letters/{id}/test", a.admin(a.testLetter))
	mux.HandleFunc("POST /admin/letters/{id}/send", a.admin(a.sendLetter))
	mux.HandleFunc("POST /admin/letters/{id}/diary", a.admin(a.diaryToggle))
	mux.HandleFunc("GET /diary", a.diaryPage)
	mux.HandleFunc("GET /diary/{id}", a.diaryLetter)
	mux.HandleFunc("GET /diary/{id}/{name}", a.diaryPic)
	mux.HandleFunc("GET /me/stop-letters", a.stopPage)
	mux.HandleFunc("POST /me/stop-letters", a.stopLetters)

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		a.ui.Error(w, r, http.StatusNotFound, ui.Page{})
	})
	return guard(http.NewCrossOriginProtection().Handler(mux))
}

// guard applies to every response: these pages hold personal data, so nothing is cached,
// framed or sent onward in a Referer, and identity headers from outside are thrown away.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(evil.HeaderHandle)
		r.Header.Del(evil.HeaderRole)
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer") // login links carry their secret in the URL
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

// ---- who's visiting

// visitor is the logged-in user on auth's own pages: the session cookie only.
func (a *app) visitor(r *http.Request) (*user, int64) {
	c, err := r.Cookie(a.cookie)
	if err != nil || c.Value == "" {
		return nil, 0
	}
	u, sid, err := a.db.session(c.Value)
	if err != nil {
		log.Printf("session: %v", err)
	}
	return u, sid
}

// role is the user's role; ADMIN_EMAILS wins over the database, so the club can't lose its admins.
func (a *app) role(u *user) string {
	if a.admins[strings.ToLower(u.Email)] {
		return evil.RoleAdmin
	}
	if u.Role == evil.RoleAdmin {
		return evil.RoleAdmin
	}
	return evil.RoleMember
}

type handler func(w http.ResponseWriter, r *http.Request, u *user, sid int64)

// signedIn lets through anyone with a session, even before they've picked a handle.
func (a *app) signedIn(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, sid := a.visitor(r)
		if u == nil {
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		h(w, r, u, sid)
	}
}

// member also needs a handle; someone without one goes to pick it first.
func (a *app) member(h handler) http.HandlerFunc {
	return a.signedIn(func(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
		if u.Handle == "" {
			http.Redirect(w, r, "/welcome?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		h(w, r, u, sid)
	})
}

func (a *app) admin(h handler) http.HandlerFunc {
	return a.member(func(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
		if a.role(u) != evil.RoleAdmin {
			a.ui.Error(w, r, http.StatusForbidden, a.page(u, ui.Page{}))
			return
		}
		h(w, r, u, sid)
	})
}

// page fills in the top bar's visitor; auth never takes it from request headers.
func (a *app) page(u *user, p ui.Page) ui.Page {
	if u != nil && u.Handle != "" {
		p.User = evil.User{Handle: u.Handle, Role: a.role(u)}
	}
	return p
}

func (a *app) render(w http.ResponseWriter, r *http.Request, code int, name string, u *user, p ui.Page) {
	a.ui.RenderStatus(w, r, code, name, a.page(u, p))
}

// fail logs an error and shows the kit's 500 page; the visitor never sees the error text.
func (a *app) fail(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	a.ui.Error(w, r, http.StatusInternalServerError, ui.Page{})
}

func back(w http.ResponseWriter, r *http.Request, to string) {
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id
}

// upkeep clears out what has run out, once now and then hourly.
func (a *app) upkeep() {
	for {
		gone, err := a.db.sweep()
		if err != nil {
			log.Printf("sweep: %v", err)
		}
		for _, h := range gone { // site forgets them too: profile, entries, awards
			a.tell("/_site/gone", map[string]string{"handle": h})
		}
		a.limit.forget(time.Now())
		time.Sleep(time.Hour)
	}
}
