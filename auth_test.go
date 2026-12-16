package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/evilclub-org/kit/mail"
	"github.com/evilclub-org/kit/ui"
)

// ---- a tiny browser over the handler, with its own cookie

type testApp struct {
	*app
	t     *testing.T
	h     http.Handler
	mails []sentMail
	clock time.Time
}

type sentMail struct{ to, link string }

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	db, err := openStore(filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatal(err)
	}
	ta := &testApp{t: t, clock: time.Now()}
	db.now = func() time.Time { return ta.clock }
	ta.app = &app{db: db, site: "https://evilclub.test", limit: newLimiter(),
		admins: map[string]bool{"boss@example.com": true}, cookie: "__Host-evil_session", secure: true}
	ta.send = func(to string, m mail.Message) error {
		ta.mails = append(ta.mails, sentMail{to, m.Button.URL})
		return nil
	}
	if ta.ui, err = ui.New(ui.Config{Kit: "/_kit/auth"}, pages, "templates/*.html"); err != nil {
		t.Fatal(err)
	}
	ta.h = ta.routes()
	return ta
}

func (ta *testApp) wait(d time.Duration) { ta.clock = ta.clock.Add(d) }

type browser struct {
	ta     *testApp
	cookie string // the session cookie's value
	header http.Header
}

func (ta *testApp) browser() *browser { return &browser{ta: ta, header: http.Header{}} }

func (b *browser) do(method, target string, form url.Values) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	r := httptest.NewRequest(method, target, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range b.header {
		r.Header[k] = v
	}
	if b.cookie != "" {
		r.AddCookie(&http.Cookie{Name: b.ta.cookie, Value: b.cookie})
	}
	w := httptest.NewRecorder()
	b.ta.h.ServeHTTP(w, r)
	for _, c := range w.Result().Cookies() {
		if c.Name == b.ta.cookie {
			b.cookie = c.Value
			if c.MaxAge < 0 {
				b.cookie = ""
			}
		}
	}
	return w
}

func (b *browser) get(target string) *httptest.ResponseRecorder { return b.do("GET", target, nil) }
func (b *browser) post(target string, form url.Values) *httptest.ResponseRecorder {
	return b.do("POST", target, form)
}

// who asks /_auth/check the way Caddy does, and returns "handle role" or "".
func (b *browser) who() string {
	w := b.get("/_auth/check")
	if w.Code != 200 {
		b.ta.t.Fatalf("check answered %d", w.Code)
	}
	return strings.TrimSpace(w.Header().Get("X-Evil-Handle") + " " + w.Header().Get("X-Evil-Role"))
}

// login runs the whole email flow and returns the path it ends on.
func (b *browser) login(email string) string {
	t := b.ta.t
	n := len(b.ta.mails)
	if w := b.post("/login", url.Values{"email": {email}, "next": {"/events"}}); w.Code != 200 {
		t.Fatalf("POST /login = %d", w.Code)
	}
	if len(b.ta.mails) != n+1 {
		t.Fatalf("no email went to %s", email)
	}
	return b.useLink(b.ta.mails[n].link)
}

func (b *browser) useLink(link string) string {
	t := b.ta.t
	u, _ := url.Parse(link)
	tok := u.Query().Get("t")
	if w := b.get("/login/link?t=" + tok); w.Code != 200 || !strings.Contains(w.Body.String(), "confirm-login") {
		t.Fatalf("link page = %d", w.Code)
	}
	w := b.post("/login/link", url.Values{"t": {tok}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("confirming = %d: %s", w.Code, w.Body)
	}
	return w.Header().Get("Location")
}

func member(t *testing.T, ta *testApp, email, handle string) *browser {
	b := ta.browser()
	if to := b.login(email); !strings.HasPrefix(to, "/welcome") {
		t.Fatalf("first login went to %s", to)
	}
	if w := b.post("/welcome", url.Values{"handle": {handle}, "next": {"/events"}}); w.Code != http.StatusSeeOther {
		t.Fatalf("picking @%s = %d", handle, w.Code)
	}
	return b
}

var tokenRE = regexp.MustCompile(`evil_[a-z0-9]{26}`)

// ---- tests

func TestFirstLogin(t *testing.T) {
	ta := newTestApp(t)
	b := ta.browser()

	b.post("/login", url.Values{"email": {"nyx@example.com"}, "next": {"/events/chess"}})
	link := ta.mails[0].link
	if !strings.HasPrefix(link, "https://evilclub.test/login/link?t=") {
		t.Fatalf("link = %s", link)
	}
	tok := strings.TrimPrefix(link, "https://evilclub.test/login/link?t=")

	// Opening the link (a mail scanner does) logs nobody in and doesn't use it up.
	for range 2 {
		if w := b.get("/login/link?t=" + tok); !strings.Contains(w.Body.String(), "log in as nyx@example.com?") {
			t.Fatal("link page doesn't ask to confirm")
		}
	}
	if b.cookie != "" {
		t.Fatal("opening the link set a cookie")
	}

	w := b.post("/login/link", url.Values{"t": {tok}})
	if to := w.Header().Get("Location"); to != "/welcome?next=%2Fevents%2Fchess" {
		t.Fatalf("confirm went to %q", to)
	}
	c := w.Result().Cookies()[0]
	if c.Name != "__Host-evil_session" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" {
		t.Errorf("cookie = %+v", c)
	}
	if b.who() != "" {
		t.Error("no handle yet, but other apps see someone")
	}

	for _, bad := range []string{"Nyx!", "a", "admin", "-nyx", "ny--x", strings.Repeat("x", 21)} {
		if w := b.post("/welcome", url.Values{"handle": {bad}}); w.Code != http.StatusBadRequest {
			t.Errorf("handle %q = %d, want 400", bad, w.Code)
		}
	}
	w = b.post("/welcome", url.Values{"handle": {"@Nyx"}, "next": {"/events/chess"}})
	if w.Header().Get("Location") != "/hello?next=%2Fevents%2Fchess" { // the questions, then on
		t.Fatalf("after the handle: %d %s", w.Code, w.Header().Get("Location"))
	}
	if got := b.who(); got != "nyx member" {
		t.Errorf("check = %q", got)
	}
	if body := b.get("/api/me").Body.String(); !strings.Contains(body, `"handle":"nyx"`) {
		t.Errorf("/api/me = %s", body)
	}

	// The same link a second time, or someone else's handle
	if w := b.post("/login/link", url.Values{"t": {tok}}); w.Code != http.StatusGone {
		t.Errorf("used link = %d, want 410", w.Code)
	}
	other := ta.browser()
	other.login("moth@example.com")
	if w := other.post("/welcome", url.Values{"handle": {"NYX"}}); !strings.Contains(w.Body.String(), "taken") {
		t.Error("a taken handle (another case) was accepted")
	}
}

func TestLinksRunOut(t *testing.T) {
	ta := newTestApp(t)
	b := ta.browser()
	b.post("/login", url.Values{"email": {"nyx@example.com"}})
	tok := strings.TrimPrefix(ta.mails[0].link, "https://evilclub.test/login/link?t=")
	ta.wait(21 * time.Minute)
	if w := b.post("/login/link", url.Values{"t": {tok}}); w.Code != http.StatusGone || !strings.Contains(w.Body.String(), "ran out") {
		t.Errorf("old link = %d", w.Code)
	}
	if w := b.post("/login/link", url.Values{"t": {"made-up"}}); w.Code != http.StatusNotFound {
		t.Errorf("made-up link = %d", w.Code)
	}
	if b.cookie != "" {
		t.Error("a dead link logged in")
	}
}

func TestSessionsSlide(t *testing.T) {
	ta := newTestApp(t)
	b := member(t, ta, "nyx@example.com", "nyx")
	for range 3 { // used every 80 days: still in after 240
		ta.wait(80 * 24 * time.Hour)
		if b.who() != "nyx member" {
			t.Fatal("an active session ran out")
		}
	}
	ta.wait(91 * 24 * time.Hour)
	if b.who() != "" {
		t.Error("a session unused for 91 days still works")
	}
}

func TestBan(t *testing.T) {
	ta := newTestApp(t)
	boss := member(t, ta, "boss@example.com", "boss")
	nyx := member(t, ta, "nyx@example.com", "nyx")
	phone := nyx.ta.browser()
	phone.login("nyx@example.com")
	token := tokenRE.FindString(nyx.post("/me/tokens", url.Values{"name": {"script"}}).Body.String())
	script := ta.browser()
	script.header.Set("Authorization", "Bearer "+token)
	if script.who() != "nyx member" {
		t.Fatal("the token doesn't work")
	}

	// a spare link, asked for before the ban
	nyx2 := ta.browser()
	nyx2.post("/login", url.Values{"email": {"nyx@example.com"}})
	spare := ta.mails[len(ta.mails)-1].link

	if w := boss.post("/admin/members/2/ban", nil); w.Code != http.StatusSeeOther {
		t.Fatalf("ban = %d", w.Code)
	}
	for name, b := range map[string]*browser{"laptop": nyx, "phone": phone, "script": script} {
		if b.who() != "" {
			t.Errorf("%s is still logged in after the ban", name)
		}
	}
	n := len(ta.mails)
	if w := nyx2.post("/login", url.Values{"email": {"nyx@example.com"}}); w.Code != 200 {
		t.Errorf("asking as banned = %d; the page must look the same", w.Code)
	}
	if len(ta.mails) != n {
		t.Error("a banned address got a login email")
	}
	tok := strings.TrimPrefix(spare, "https://evilclub.test/login/link?t=")
	if w := nyx2.post("/login/link", url.Values{"t": {tok}}); w.Code != http.StatusForbidden {
		t.Errorf("banned using an old link = %d", w.Code)
	}
	if w := boss.post("/admin/members/2/unban", nil); w.Code != http.StatusSeeOther {
		t.Fatalf("unban = %d", w.Code)
	}
	if nyx.who() != "" {
		t.Error("unban brought old sessions back; they should log in again")
	}
}

func TestAdminGuards(t *testing.T) {
	ta := newTestApp(t)
	boss := member(t, ta, "boss@example.com", "boss")
	nyx := member(t, ta, "nyx@example.com", "nyx")

	if w := nyx.get("/admin/members"); w.Code != http.StatusForbidden {
		t.Errorf("member on admin page = %d", w.Code)
	}
	if w := nyx.post("/admin/members/1/ban", nil); w.Code != http.StatusForbidden {
		t.Errorf("member banning = %d", w.Code)
	}
	if w := boss.post("/admin/members/2/admin", nil); w.Code != http.StatusSeeOther || nyx.who() != "nyx admin" {
		t.Fatal("promoting didn't work")
	}
	// nyx is an admin now, but can't touch boss (ADMIN_EMAILS) or themself
	for _, p := range []string{"/admin/members/1/ban", "/admin/members/1/member", "/admin/members/2/member", "/admin/members/2/ban"} {
		if w := nyx.post(p, nil); w.Code != http.StatusForbidden {
			t.Errorf("POST %s = %d, want 403", p, w.Code)
		}
	}
	if w := boss.get("/admin/members"); w.Code != 200 || !strings.Contains(w.Body.String(), "nyx@example.com") {
		t.Errorf("members page = %d", w.Code)
	}
	if list, _ := ta.db.activity(10); list[0].What != "@boss made an admin: @nyx" {
		t.Errorf("activity says %q", list[0].What)
	}
	if w := boss.get("/admin/members.csv"); !strings.Contains(w.Body.String(), "nyx,nyx@example.com,admin") {
		t.Errorf("csv = %s", w.Body)
	}
}

// Nothing from outside can claim to be someone: not headers, not a request from another site.
func TestForgery(t *testing.T) {
	ta := newTestApp(t)
	member(t, ta, "boss@example.com", "boss")
	eve := ta.browser()
	eve.header.Set("X-Evil-Handle", "boss")
	eve.header.Set("X-Evil-Role", "admin")
	if w := eve.get("/me"); w.Code != http.StatusSeeOther {
		t.Errorf("/me with forged headers = %d", w.Code)
	}
	if w := eve.get("/login"); strings.Contains(w.Body.String(), "@boss") {
		t.Error("the top bar believed a forged header")
	}
	eve.header = http.Header{"Authorization": {"Bearer evil_madeup"}}
	if eve.who() != "" {
		t.Error("a made-up token logged in")
	}

	nyx := member(t, ta, "nyx@example.com", "nyx")
	nyx.header.Set("Sec-Fetch-Site", "cross-site")
	if w := nyx.post("/me/leave", nil); w.Code != http.StatusForbidden {
		t.Errorf("cross-site POST = %d, want 403", w.Code)
	}
}

func TestRateLimit(t *testing.T) {
	ta := newTestApp(t)
	b := ta.browser()
	for i := range 6 {
		w := b.post("/login", url.Values{"email": {"Nyx@Example.com"}})
		if want := map[bool]int{true: 200, false: 429}[i < 5]; w.Code != want {
			t.Errorf("try %d = %d, want %d", i+1, w.Code, want)
		}
	}
	if len(ta.mails) != 5 {
		t.Errorf("%d emails went out, want 5", len(ta.mails))
	}
}

func TestDevices(t *testing.T) {
	ta := newTestApp(t)
	laptop := member(t, ta, "nyx@example.com", "nyx")
	w := laptop.post("/me/devices/link", nil)
	i := strings.Index(w.Body.String(), "https://evilclub.test/login/link?t=")
	link := w.Body.String()[i : i+len("https://evilclub.test/login/link?t=")+26]

	phone := ta.browser()
	if to := phone.useLink(link); to != "/" {
		t.Errorf("device link went to %s", to)
	}
	if phone.who() != "nyx member" {
		t.Fatal("the device link didn't log the phone in")
	}
	page := laptop.get("/me").Body.String()
	if len(regexp.MustCompile(`/me/devices/\d+/logout`).FindAllString(page, -1)) != 2 {
		t.Fatal("/me doesn't list both devices")
	}
	// log the phone out from the laptop: session 2 belongs to the phone
	laptop.post("/me/devices/2/logout", nil)
	if phone.who() != "" || laptop.who() != "nyx member" {
		t.Error("logging out one device hit the wrong one")
	}

	// someone else's session id does nothing
	moth := member(t, ta, "moth@example.com", "moth")
	moth.post("/me/devices/1/logout", nil)
	if laptop.who() != "nyx member" {
		t.Error("another member logged nyx out")
	}
}

func TestLeave(t *testing.T) {
	ta := newTestApp(t)
	nyx := member(t, ta, "nyx@example.com", "nyx")
	nyx.post("/me/leave", nil)
	if !strings.Contains(nyx.get("/me").Body.String(), "leaving.") {
		t.Fatal("/me doesn't say the account is leaving")
	}
	ta.wait(13 * 24 * time.Hour)
	ta.db.sweep()
	if nyx.who() != "nyx member" {
		t.Fatal("deleted before the 14 days were up")
	}
	ta.wait(2 * 24 * time.Hour)
	ta.db.sweep()
	if nyx.who() != "" {
		t.Fatal("still here after 14 days")
	}
	if u, _ := ta.db.userByEmail("nyx@example.com"); u != nil {
		t.Error("the account row is still there")
	}
}

func TestImport(t *testing.T) {
	ta := newTestApp(t)
	f := filepath.Join(t.TempDir(), "submissions.jsonl")
	os.WriteFile(f, []byte(`{"email":"Pixel@example.com","first_name":"Pixel","last_name":"Park","created_at":"2026-10-01T10:00:00Z"}
{"email":"not an email","first_name":"x"}
`), 0o600)
	if err := importUsers(ta.db, []string{f, f}); err != nil {
		t.Fatal(err)
	}
	b := ta.browser()
	b.login("pixel@example.com")
	page := b.get("/welcome").Body.String()
	if !strings.Contains(page, "welcome back, Pixel Park.") || !strings.Contains(page, `value="pixel"`) {
		t.Error("the welcome page doesn't greet the old sign-up or suggest a handle")
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/events/chess?x=1": "/events/chess?x=1",
		"":                  "/",
		"//evil.example":    "/",
		"/\\evil.example":   "/",
		"/\t/evil.example":  "/",
		"https://x.example": "/",
		"javascript:alert":  "/",
		"/login?next=/me":   "/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMailHeaders(t *testing.T) {
	m := string(build("club@example.com", "a@example.com\r\nBcc: b@example.com", "hi\nthere", "text", "<p>html</p>", nil, nil))
	if strings.Contains(m, "\r\nBcc:") {
		t.Error("a line break in To made a new header")
	}
	if !strings.Contains(m, "multipart/alternative") || !strings.Contains(m, "text/html") {
		t.Error("not a text+html message")
	}
}

// The internal API needs the shared key, and never hands out an email.
func TestInternal(t *testing.T) {
	ta := newTestApp(t)
	ta.key = "k3y"
	member(t, ta, "nyx@example.com", "nyx")
	site := ta.browser()
	if w := site.get("/_auth/members"); w.Code != http.StatusForbidden {
		t.Fatalf("members without the key = %d", w.Code)
	}
	site.header.Set("X-Evil-Key", "wrong")
	if w := site.get("/_auth/members"); w.Code != http.StatusForbidden {
		t.Fatalf("members with a wrong key = %d", w.Code)
	}
	site.header.Set("X-Evil-Key", "k3y")
	body := site.get("/_auth/members").Body.String()
	if !strings.Contains(body, `"handle":"nyx"`) || strings.Contains(body, "@example.com") {
		t.Errorf("members = %s", body)
	}
	n := len(ta.mails)
	r := httptest.NewRequest("POST", "/_auth/send", strings.NewReader(`{"handles":["nyx","ghost"],"subject":"hi","text":"hello","link":"/events"}`))
	r.Header.Set("X-Evil-Key", "k3y")
	w := httptest.NewRecorder()
	ta.h.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `"sent":1`) || !strings.Contains(w.Body.String(), `"missing":["ghost"]`) {
		t.Errorf("send = %s", w.Body)
	}
	if len(ta.mails) != n+1 || ta.mails[n].to != "nyx@example.com" || ta.mails[n].link != "https://evilclub.test/events" {
		t.Errorf("mail = %+v", ta.mails[n:])
	}
}
