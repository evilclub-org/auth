package main

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	netmail "net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/evilclub-org/kit/mail"
)

type sentLetter struct {
	to    string
	m     mail.Message
	extra map[string]string
	pics  []pic
}

// The whole round: write, add a picture, send to me, send to the ticked, log, stop link.
func TestLetters(t *testing.T) {
	ta := newTestApp(t)
	var mu sync.Mutex
	var got []sentLetter
	ta.mailer = func(to string, m mail.Message, extra [][2]string, pics []pic) error {
		h := map[string]string{}
		for _, e := range extra {
			h[e[0]] = e[1]
		}
		mu.Lock()
		got = append(got, sentLetter{to, m, h, pics})
		mu.Unlock()
		if to == "bounce@example.com" {
			return http.ErrHandlerTimeout // a mail server saying no
		}
		return nil
	}
	ta.sleep = func(time.Duration) {}
	ta.sending = map[int64]bool{}

	boss := member(t, ta, "boss@example.com", "boss")
	nyx := member(t, ta, "nyx@example.com", "nyx")
	ta.db.db.Exec(`INSERT INTO users (email, name, source, created_at) VALUES ('kostya@example.com', 'Kostya Serov', 'signup', 1), ('bounce@example.com', '', 'signup', 1), ('banned@example.com', '', 'signup', 1)`)
	ta.db.db.Exec(`UPDATE users SET banned_at = 1 WHERE email = 'banned@example.com'`)

	if w := nyx.get("/admin/letters"); w.Code != http.StatusForbidden {
		t.Fatalf("a member sees letters: %d", w.Code)
	}
	w := boss.post("/admin/letters", nil)
	page := w.Header().Get("Location")
	if page != "/admin/letters/1" {
		t.Fatalf("new letter went to %q", page)
	}
	boss.post(page, url.Values{"subject": {"winter\r\nBcc: x@example.com"}, "preheader": {"a hint"},
		"body": {"Hi {first}, it's me\r\n\r\n[$ open evilclub.org](https://evilclub.org/)\r\n\r\n![the board](chess.png)\r\n\r\nbye"}})

	// a picture, uploaded
	var img bytes.Buffer
	png.Encode(&img, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("pic", "Chess.PNG")
	fw.Write(img.Bytes())
	mw.Close()
	r := httptest.NewRequest("POST", page+"/pics", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.AddCookie(&http.Cookie{Name: ta.cookie, Value: boss.cookie})
	rec := httptest.NewRecorder()
	ta.h.ServeHTTP(rec, r)
	if loc := rec.Header().Get("Location"); !strings.HasSuffix(loc, "did=pic") {
		t.Fatalf("picture upload went to %q (%d)", loc, rec.Code)
	}
	if w := boss.get(page + "/pics/chess.png"); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Errorf("picture = %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if w := boss.get(page + "/preview"); !strings.Contains(w.Body.String(), `src="/admin/letters/1/pics/chess.png"`) || !strings.Contains(w.Body.String(), "Hi boss, it") {
		t.Error("the preview lacks the picture or the name")
	}

	// not to everyone before it went to me
	if loc := boss.post(page+"/send", url.Values{"to": {"2"}}).Header().Get("Location"); !strings.HasSuffix(loc, "did=test-first") {
		t.Fatalf("untested send went to %q", loc)
	}
	boss.post(page+"/test", nil)
	if len(got) != 1 || got[0].to != "boss@example.com" || got[0].extra["Reply-To"] != "boss@example.com" || got[0].extra["List-Unsubscribe"] != "" || len(got[0].pics) != 1 {
		t.Fatalf("test send = %+v", got)
	}

	// the page lists everyone with an address, joined or not, but not the banned
	list := boss.get(page).Body.String()
	for _, want := range []string{"nyx@example.com", "kostya@example.com", "<td>Kostya</td>", "bounce@example.com"} {
		if !strings.Contains(list, want) {
			t.Errorf("recipients lack %s", want)
		}
	}
	if strings.Contains(list, "banned@example.com") {
		t.Error("a banned account is listed")
	}

	var ids []string
	for _, e := range []string{"nyx@example.com", "kostya@example.com", "bounce@example.com"} {
		u, _ := ta.db.userByEmail(e)
		ids = append(ids, itoa(u.ID))
	}
	got = nil
	boss.post(page+"/send", url.Values{"to": ids})
	waitFor(t, func() bool { l, _ := ta.db.letter(1); return l.Sent+l.Failed == 3 })
	l, _ := ta.db.letter(1)
	if l.Sent != 2 || l.Failed != 1 {
		t.Fatalf("sent %d, failed %d", l.Sent, l.Failed)
	}
	var kostya sentLetter
	for _, g := range got {
		if g.to == "kostya@example.com" {
			kostya = g
		}
	}
	if !strings.HasPrefix(kostya.m.Paras[0], "Hi Kostya,") || kostya.m.Subject != "winter Bcc: x@example.com" {
		t.Errorf("kostya got %q / %q", kostya.m.Paras[0], kostya.m.Subject)
	}
	stop := strings.Trim(kostya.extra["List-Unsubscribe"], "<>")
	if !strings.HasPrefix(stop, "https://evilclub.test/me/stop-letters?t=stop_") || !strings.Contains(kostya.m.Footer, stop) {
		t.Fatalf("stop link %q, footer %q", stop, kostya.m.Footer)
	}

	// pressing send again only retries the one that failed
	got = nil
	boss.post(page+"/send", url.Values{"to": ids})
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 })
	if got[0].to != "bounce@example.com" {
		t.Errorf("the retry went to %s", got[0].to)
	}

	// the one-click stop, as a mail app sends it, without a session
	u, _ := url.Parse(stop)
	if w := ta.browser().post(u.RequestURI(), url.Values{"List-Unsubscribe": {"One-Click"}}); w.Code != 200 {
		t.Fatalf("stop = %d", w.Code)
	}
	if !strings.Contains(boss.get("/admin/letters/1").Body.String(), "stopped letters") {
		t.Error("the stop doesn't show")
	}
	if w := ta.browser().post("/me/stop-letters?t=stop_nonsense", nil); w.Code != http.StatusNotFound {
		t.Errorf("a made-up stop link = %d", w.Code)
	}
	// and the log shows who got it
	if !strings.Contains(boss.get(page).Body.String(), "failed: ") {
		t.Error("the log doesn't show the failure")
	}

	// the diary: nothing until an admin puts it there, then anyone reads it without names
	anyone := ta.browser()
	if w := anyone.get("/diary/1"); w.Code != http.StatusNotFound {
		t.Errorf("a letter not in the diary = %d", w.Code)
	}
	if w := anyone.get("/diary/1/chess.png"); w.Code != http.StatusNotFound {
		t.Errorf("its picture = %d", w.Code)
	}
	if w := nyx.post(page+"/diary", url.Values{"on": {"1"}}); w.Code != http.StatusForbidden {
		t.Errorf("a member put it in the diary: %d", w.Code)
	}
	boss.post(page+"/diary", url.Values{"on": {"1"}})
	if w := anyone.get("/diary"); !strings.Contains(w.Body.String(), `href="/diary/1"`) {
		t.Error("the diary doesn't list it")
	}
	w = anyone.get("/diary/1")
	html := w.Body.String()
	if w.Code != 200 || !strings.Contains(html, "Hi there, it") || !strings.Contains(html, `src="/diary/1/chess.png"`) {
		t.Errorf("diary page = %d", w.Code)
	}
	for _, private := range []string{"nyx@example.com", "kostya@example.com", "boss@example.com", "Kostya", "stop-letters", "stop_"} {
		if strings.Contains(html, private) {
			t.Errorf("the diary page shows %q", private)
		}
	}
	if w := anyone.get("/diary/1/chess.png"); w.Code != 200 {
		t.Errorf("its picture = %d", w.Code)
	}
	boss.post(page+"/diary", url.Values{"on": {"0"}})
	if w := anyone.get("/diary/1"); w.Code != http.StatusNotFound {
		t.Errorf("taken out, still shown: %d", w.Code)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// An email with pictures parses back: related → alternative (text, html) + the picture by
// Content-ID; extra headers lose their line breaks.
func TestBuildWithPictures(t *testing.T) {
	raw := build("club@example.com", "a@example.com", "hi", "text", `<img src="cid:chess.png">`,
		[][2]string{{"Reply-To", "u@example.com\r\nBcc: x@example.com"}}, []pic{{Name: "chess.png", Type: "image/png", Data: bytes.Repeat([]byte{1, 2, 3}, 100)}})
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if rt := msg.Header.Get("Reply-To"); rt != "u@example.com Bcc: x@example.com" {
		t.Errorf("Reply-To = %q", rt)
	}
	if msg.Header.Get("Bcc") != "" {
		t.Error("a header was injected")
	}
	mt, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if mt != "multipart/related" {
		t.Fatalf("type = %s", mt)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	first, _ := mr.NextPart()
	if mt, _, _ := mime.ParseMediaType(first.Header.Get("Content-Type")); mt != "multipart/alternative" {
		t.Errorf("first part = %s", mt)
	}
	io.Copy(io.Discard, first)
	p, err := mr.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(base64.NewDecoder(base64.StdEncoding, p))
	if p.Header.Get("Content-ID") != "<chess.png>" || !bytes.Equal(data, bytes.Repeat([]byte{1, 2, 3}, 100)) {
		t.Errorf("picture part: %v, %d bytes", p.Header, len(data))
	}
}
