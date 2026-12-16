package main

// Letters: the club's big emails, written in admin → letters and sent to everyone auth has an
// address for, including people who signed up on the old site and never logged in. An admin
// sends one to themselves first; then to the ticked people, one every few seconds. Every send
// is logged (who, which address, when, any error), and every letter carries a one-click link
// that stops letters for that person. Login emails still reach them.

import (
	"database/sql"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/mail"
	"github.com/evilclub-org/kit/ui"
)

const letterSchema = `
CREATE TABLE IF NOT EXISTS letters (
  id         INTEGER PRIMARY KEY,
  subject    TEXT NOT NULL DEFAULT '',
  preheader  TEXT NOT NULL DEFAULT '',
  body       TEXT NOT NULL DEFAULT '',  -- paragraphs; {first}, [text](link), ![alt](picture), [$ button](link)
  created_at INTEGER NOT NULL,
  changed_at INTEGER NOT NULL,
  tested_at  INTEGER                    -- last "send to me" after the last change
);
CREATE TABLE IF NOT EXISTS letter_pics (
  letter_id INTEGER NOT NULL REFERENCES letters(id) ON DELETE CASCADE,
  name      TEXT NOT NULL,
  type      TEXT NOT NULL,
  data      BLOB NOT NULL,
  PRIMARY KEY (letter_id, name)
);
CREATE TABLE IF NOT EXISTS letter_sends (     -- the log: who got which letter, at which address
  letter_id INTEGER NOT NULL REFERENCES letters(id) ON DELETE CASCADE,
  user_id   INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  email     TEXT NOT NULL,
  at        INTEGER NOT NULL,
  err       TEXT NOT NULL DEFAULT '',          -- '' = delivered to the mail server
  stop_hash BLOB UNIQUE,                       -- this email's "stop these letters" link
  PRIMARY KEY (letter_id, user_id)
);
CREATE TABLE IF NOT EXISTS letter_stops (
  user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  at      INTEGER NOT NULL
);`

const (
	letterGap    = 3 * time.Second // between two emails: the mail server dislikes bursts
	letterPicMax = 3 << 20
)

type letter struct {
	ID                       int64
	Subject, Preheader, Body string
	Created, Changed, Tested time.Time
	Sent, Failed             int
}

// Ready says the letter was sent to an admin after its last change, so it may go to everyone.
func (l letter) Ready() bool { return !l.Tested.IsZero() && !l.Tested.Before(l.Changed) }

type letterSend struct {
	UserID        int64
	Handle, Email string
	At            time.Time
	Err           string
}

type recipient struct {
	user
	First   string    // what {first} becomes for them
	Got     bool      // already sent this letter
	Stopped bool      // asked for no letters
	Failed  string    // the last try's error, if it failed
	At      time.Time // when it was sent (or last tried)
}

type picRow struct{ Name, Size string }

func (s *store) letters() ([]letter, error) {
	rows, err := s.db.Query(`SELECT id, subject, preheader, body, created_at, changed_at, tested_at,
	  (SELECT count(*) FROM letter_sends x WHERE x.letter_id = l.id AND x.err = ''),
	  (SELECT count(*) FROM letter_sends x WHERE x.letter_id = l.id AND x.err != '')
	  FROM letters l ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []letter{}
	for rows.Next() {
		l, err := scanLetter(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *l)
	}
	return list, rows.Err()
}

func scanLetter(row interface{ Scan(...any) error }) (*letter, error) {
	var l letter
	var created, changed int64
	var tested sql.NullInt64
	if err := row.Scan(&l.ID, &l.Subject, &l.Preheader, &l.Body, &created, &changed, &tested, &l.Sent, &l.Failed); err != nil {
		return nil, err
	}
	l.Created, l.Changed = time.Unix(created, 0), time.Unix(changed, 0)
	if tested.Valid {
		l.Tested = time.Unix(tested.Int64, 0)
	}
	return &l, nil
}

func (s *store) letter(id int64) (*letter, error) {
	l, err := scanLetter(s.db.QueryRow(`SELECT id, subject, preheader, body, created_at, changed_at, tested_at,
	  (SELECT count(*) FROM letter_sends x WHERE x.letter_id = l.id AND x.err = ''),
	  (SELECT count(*) FROM letter_sends x WHERE x.letter_id = l.id AND x.err != '')
	  FROM letters l WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return l, err
}

func (s *store) newLetter() (int64, error) {
	now := s.now().Unix()
	res, err := s.db.Exec(`INSERT INTO letters (created_at, changed_at) VALUES (?, ?)`, now, now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// saveLetter changes the text; a letter that changed must be sent to an admin again.
func (s *store) saveLetter(id int64, subject, preheader, body string) error {
	same := `subject = ? AND preheader = ? AND body = ?` // SQLite reads the old row here
	_, err := s.db.Exec(`UPDATE letters SET subject = ?, preheader = ?, body = ?,
	  changed_at = CASE WHEN `+same+` THEN changed_at ELSE ? END,
	  tested_at = CASE WHEN `+same+` THEN tested_at END WHERE id = ?`,
		subject, preheader, body, subject, preheader, body, s.now().Unix(), subject, preheader, body, id)
	return err
}

func (s *store) touchLetter(id int64) error { // a picture changed
	_, err := s.db.Exec(`UPDATE letters SET changed_at = ?, tested_at = NULL WHERE id = ?`, s.now().Unix(), id)
	return err
}

func (s *store) testedLetter(id int64) error {
	_, err := s.db.Exec(`UPDATE letters SET tested_at = ? WHERE id = ?`, s.now().Unix(), id)
	return err
}

func (s *store) deleteLetter(id int64) error {
	_, err := s.db.Exec(`DELETE FROM letters WHERE id = ? AND NOT EXISTS (SELECT 1 FROM letter_sends WHERE letter_id = ?)`, id, id)
	return err
}

func (s *store) letterPics(id int64, withData bool) ([]pic, error) {
	cols := `name, type, length(data)`
	if withData {
		cols = `name, type, data`
	}
	rows, err := s.db.Query(`SELECT `+cols+` FROM letter_pics WHERE letter_id = ? ORDER BY name`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []pic{}
	for rows.Next() {
		var p pic
		if withData {
			err = rows.Scan(&p.Name, &p.Type, &p.Data)
		} else {
			var n int
			err = rows.Scan(&p.Name, &p.Type, &n)
			p.Data = make([]byte, 0, n) // the size, for the page
		}
		if err != nil {
			return nil, err
		}
		list = append(list, p)
	}
	return list, rows.Err()
}

func (s *store) letterPic(id int64, name string) (*pic, error) {
	var p pic
	err := s.db.QueryRow(`SELECT name, type, data FROM letter_pics WHERE letter_id = ? AND name = ?`, id, name).Scan(&p.Name, &p.Type, &p.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &p, err
}

func (s *store) addLetterPic(id int64, p pic) error {
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO letter_pics (letter_id, name, type, data) VALUES (?, ?, ?, ?)`, id, p.Name, p.Type, p.Data); err != nil {
		return err
	}
	return s.touchLetter(id)
}

func (s *store) dropLetterPic(id int64, name string) error {
	if _, err := s.db.Exec(`DELETE FROM letter_pics WHERE letter_id = ? AND name = ?`, id, name); err != nil {
		return err
	}
	return s.touchLetter(id)
}

// recipients is everyone with an address: joined or not, minus banned and leaving accounts.
func (s *store) recipients(letterID int64) ([]recipient, error) {
	rows, err := s.db.Query(`SELECT x.err IS NOT NULL AND x.err = '', coalesce(x.err, ''), coalesce(x.at, 0),
	  EXISTS (SELECT 1 FROM letter_stops t WHERE t.user_id = u.id), `+userCols+`
	  FROM users u LEFT JOIN letter_sends x ON x.letter_id = ? AND x.user_id = u.id WHERE u.banned_at IS NULL AND u.delete_at IS NULL ORDER BY u.handle IS NULL, u.handle, u.name, u.email`, letterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []recipient{}
	for rows.Next() {
		var r recipient
		var at int64
		u, err := scanUser(rows, &r.Got, &r.Failed, &at, &r.Stopped)
		if err != nil {
			return nil, err
		}
		r.user, r.First = *u, firstName(u)
		if at > 0 {
			r.At = time.Unix(at, 0)
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

func (s *store) letterLog(id int64) ([]letterSend, error) {
	rows, err := s.db.Query(`SELECT x.user_id, coalesce(u.handle, ''), x.email, x.at, x.err
	  FROM letter_sends x LEFT JOIN users u ON u.id = x.user_id WHERE x.letter_id = ? ORDER BY x.at DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []letterSend{}
	for rows.Next() {
		var l letterSend
		var at int64
		if err := rows.Scan(&l.UserID, &l.Handle, &l.Email, &at, &l.Err); err != nil {
			return nil, err
		}
		l.At = time.Unix(at, 0)
		list = append(list, l)
	}
	return list, rows.Err()
}

func (s *store) logSend(letterID, userID int64, email, errText string, stopHash []byte) error {
	_, err := s.db.Exec(`INSERT OR REPLACE INTO letter_sends (letter_id, user_id, email, at, err, stop_hash) VALUES (?, ?, ?, ?, ?, ?)`,
		letterID, userID, email, s.now().Unix(), errText, stopHash)
	return err
}

// stopByLink finds whose "stop these letters" link this is, and stops (or restarts) their letters.
func (s *store) stopByLink(hash []byte, stop bool) (*user, error) {
	var id int64
	err := s.db.QueryRow(`SELECT user_id FROM letter_sends WHERE stop_hash = ?`, hash).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if stop {
		_, err = s.db.Exec(`INSERT OR IGNORE INTO letter_stops (user_id, at) VALUES (?, ?)`, id, s.now().Unix())
	} else {
		_, err = s.db.Exec(`DELETE FROM letter_stops WHERE user_id = ?`, id)
	}
	if err != nil {
		return nil, err
	}
	return s.userByID(id)
}

// ---- writing it

// firstName is what {first} becomes: the first word of their name, else their handle.
func firstName(u *user) string {
	if f := strings.Fields(u.Name); len(f) > 0 {
		return f[0]
	}
	if u.Handle != "" {
		return u.Handle
	}
	return "there"
}

// letterMail is the email one person gets. stop is their "stop these letters" link ("" in a
// preview); picURL is nil for a real email, whose pictures are parts of it.
func (a *app) letterMail(l *letter, u *user, stop string, picURL func(string) string) mail.Message {
	body := strings.ReplaceAll(strings.ReplaceAll(l.Body, "\r", ""), "{first}", firstName(u))
	m := mail.Message{Subject: l.Subject, Preheader: l.Preheader, Paras: strings.Split(body, "\n\n"),
		NoSignoff: true, SiteURL: a.site, PicURL: picURL,
		Footer: "You get this because you signed up for evil club."}
	if stop != "" {
		m.Footer += " [Stop these letters](" + stop + ")."
	}
	return m
}

// ---- admin pages

type lettersData struct{ Letters []letter }

func (a *app) lettersPage(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	list, err := a.db.letters()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "letters", me, ui.Page{Title: "letters · admin", Path: "~/admin/letters",
		Side: adminSide, Current: "letters", Width: "wide", Data: lettersData{list}})
}

func (a *app) addLetter(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	id, err := a.db.newLetter()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	back(w, r, "/admin/letters/"+strconv.FormatInt(id, 10))
}

type letterData struct {
	L                        *letter
	Subject, Preheader, Body ui.Field
	Pics                     []picRow
	To                       []recipient // not sent yet (failed ones included): the ticked list
	Got, Stopped             []recipient
	Log                      []letterSend
	Sending                  bool
	Picked                   int // how many are ticked by default
	Did                      string
	InDiary                  bool
}

func (a *app) letterPage(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	l, err := a.db.letter(pathID(r))
	if err != nil || l == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	d := letterData{L: l, Did: r.URL.Query().Get("did"),
		Subject:   ui.Field{Name: "subject", Label: "subject", Value: l.Subject, Required: true},
		Preheader: ui.Field{Name: "preheader", Label: "preview line", Value: l.Preheader, Hint: "the grey line inboxes show next to the subject"},
		Body: ui.Field{Name: "body", Label: "letter", Type: "textarea", Rows: 24, Value: l.Body,
			Hint: "A blank line between paragraphs. {first} is their first name. [text](link) is a link, [$ open evilclub.org](https://evilclub.org/) a button, ![what it shows](stickers.jpg) a picture you uploaded below."}}
	pics, err := a.db.letterPics(l.ID, false)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	for _, p := range pics {
		d.Pics = append(d.Pics, picRow{p.Name, strconv.Itoa((cap(p.Data)+1023)/1024) + " KB"})
	}
	all, err := a.db.recipients(l.ID)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d.To, d.Got, d.Stopped = []recipient{}, []recipient{}, []recipient{}
	for _, t := range all {
		switch {
		case t.Got:
			d.Got = append(d.Got, t)
		case t.Stopped:
			d.Stopped = append(d.Stopped, t)
		default:
			d.To = append(d.To, t)
		}
	}
	d.Picked = len(d.To)
	if d.Log, err = a.db.letterLog(l.ID); err != nil {
		a.fail(w, r, err)
		return
	}
	if d.InDiary, err = a.db.inDiary(l.ID); err != nil {
		a.fail(w, r, err)
		return
	}
	a.sendingMu.Lock()
	d.Sending = a.sending[l.ID]
	a.sendingMu.Unlock()
	a.render(w, r, http.StatusOK, "letter", me, ui.Page{Title: "letter · admin", Path: "~/admin/letters/" + strconv.FormatInt(l.ID, 10),
		Side: adminSide, Current: "letters", Width: "wide", Refresh: d.Sending, Data: d})
}

func (a *app) notFoundOr(w http.ResponseWriter, r *http.Request, me *user, err error) {
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.ui.Error(w, r, http.StatusNotFound, a.page(me, ui.Page{}))
}

func (a *app) saveLetter(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	l, err := a.db.letter(pathID(r))
	if err != nil || l == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	clean := func(s string, n int) string {
		s = strings.TrimSpace(strings.ReplaceAll(s, "\r", ""))
		if len(s) > n {
			s = s[:n]
		}
		return s
	}
	subject := strings.ReplaceAll(clean(r.FormValue("subject"), 200), "\n", " ")
	preheader := strings.ReplaceAll(clean(r.FormValue("preheader"), 200), "\n", " ")
	if err := a.db.saveLetter(l.ID, subject, preheader, clean(r.FormValue("body"), 50000)); err != nil {
		a.fail(w, r, err)
		return
	}
	back(w, r, "/admin/letters/"+strconv.FormatInt(l.ID, 10)+"?did=saved")
}

func (a *app) dropLetter(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	if err := a.db.deleteLetter(pathID(r)); err != nil {
		a.fail(w, r, err)
		return
	}
	back(w, r, "/admin/letters")
}

var picNameRE = regexp.MustCompile(`[^a-z0-9._-]+`)

func (a *app) addPic(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	l, err := a.db.letter(pathID(r))
	if err != nil || l == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	to := "/admin/letters/" + strconv.FormatInt(l.ID, 10)
	r.Body = http.MaxBytesReader(w, r.Body, letterPicMax+64<<10)
	f, hdr, err := r.FormFile("pic")
	if err != nil {
		back(w, r, to+"?did=pic-too-big")
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, letterPicMax+1))
	if err != nil || len(data) > letterPicMax {
		back(w, r, to+"?did=pic-too-big")
		return
	}
	kind := http.DetectContentType(data)
	if kind != "image/jpeg" && kind != "image/png" && kind != "image/gif" {
		back(w, r, to+"?did=pic-kind")
		return
	}
	name := strings.Trim(picNameRE.ReplaceAllString(strings.ToLower(hdr.Filename), "-"), "-.")
	if name == "" {
		name = "picture"
	}
	if err := a.db.addLetterPic(l.ID, pic{Name: name, Type: kind, Data: data}); err != nil {
		a.fail(w, r, err)
		return
	}
	back(w, r, to+"?did=pic")
}

func (a *app) dropPic(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	if err := a.db.dropLetterPic(pathID(r), r.PathValue("name")); err != nil {
		a.fail(w, r, err)
		return
	}
	back(w, r, "/admin/letters/"+strconv.FormatInt(pathID(r), 10))
}

func (a *app) showPic(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	p, err := a.db.letterPic(pathID(r), r.PathValue("name"))
	if err != nil || p == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	w.Header().Set("Content-Type", p.Type)
	w.Write(p.Data)
}

// previewLetter is the email as the admin would get it, pictures served from here.
func (a *app) previewLetter(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	l, err := a.db.letter(pathID(r))
	if err != nil || l == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	base := "/admin/letters/" + strconv.FormatInt(l.ID, 10) + "/pics/"
	html, err := a.letterMail(l, me, a.site+"/me/stop-letters?t=preview", func(n string) string { return base + n }).HTML()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, html)
}

// testLetter sends it to the admin pressing the button: required before it can go to everyone.
func (a *app) testLetter(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	l, err := a.db.letter(pathID(r))
	if err != nil || l == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	to := "/admin/letters/" + strconv.FormatInt(l.ID, 10)
	if err := a.sendLetterTo(l, me, "", me.Email); err != nil {
		log.Printf("letter %d to its admin: %v", l.ID, err)
		back(w, r, to+"?did=test-failed")
		return
	}
	a.db.testedLetter(l.ID)
	back(w, r, to+"?did=tested")
}

// sendLetterTo sends one person their copy; replies go to replyTo, the admin who sent it.
// With no stop token it's a test, and its footer has no stop link.
func (a *app) sendLetterTo(l *letter, u *user, stopToken, replyTo string) error {
	pics, err := a.db.letterPics(l.ID, true)
	if err != nil {
		return err
	}
	stop := ""
	extra := [][2]string{}
	if stopToken != "" {
		stop = a.site + "/me/stop-letters?t=" + stopToken
		extra = append(extra, [2]string{"List-Unsubscribe", "<" + stop + ">"},
			[2]string{"List-Unsubscribe-Post", "List-Unsubscribe=One-Click"})
	}
	if replyTo != "" {
		extra = append(extra, [2]string{"Reply-To", replyTo})
	}
	return a.mailer(u.Email, a.letterMail(l, u, stop, nil), extra, pics)
}

// sendLetter starts sending to the ticked people, in the background. Pressing it again
// (after a restart, or for the ones that failed) skips everyone it already reached.
func (a *app) sendLetter(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	l, err := a.db.letter(pathID(r))
	if err != nil || l == nil {
		a.notFoundOr(w, r, me, err)
		return
	}
	to := "/admin/letters/" + strconv.FormatInt(l.ID, 10)
	if !l.Ready() {
		back(w, r, to+"?did=test-first")
		return
	}
	r.ParseForm()
	ids := map[int64]bool{}
	for _, v := range r.Form["to"] {
		if id, err := strconv.ParseInt(v, 10, 64); err == nil {
			ids[id] = true
		}
	}
	all, err := a.db.recipients(l.ID)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	var list []user
	for _, t := range all {
		if ids[t.ID] && !t.Got && !t.Stopped {
			list = append(list, t.user)
		}
	}
	if len(list) == 0 {
		back(w, r, to+"?did=nobody")
		return
	}
	a.sendingMu.Lock()
	if a.sending[l.ID] {
		a.sendingMu.Unlock()
		back(w, r, to+"?did=busy")
		return
	}
	a.sending[l.ID] = true
	a.sendingMu.Unlock()
	a.db.log("@" + me.Handle + " started sending the letter \"" + l.Subject + "\" to " + strconv.Itoa(len(list)) + " people")
	go a.sendAll(*l, list, me.Email)
	back(w, r, to+"?did=sending")
}

func (a *app) sendAll(l letter, list []user, replyTo string) {
	defer func() {
		a.sendingMu.Lock()
		delete(a.sending, l.ID)
		a.sendingMu.Unlock()
	}()
	sent, failed := 0, 0
	for i, u := range list {
		if i > 0 {
			a.sleep(letterGap)
		}
		token, hash := secret("stop_")
		errText := ""
		if err := a.sendLetterTo(&l, &u, token, replyTo); err != nil {
			errText = err.Error()
			log.Printf("letter %d to user %d: %v", l.ID, u.ID, err)
			failed++
		} else {
			sent++
		}
		if err := a.db.logSend(l.ID, u.ID, u.Email, errText, hash); err != nil {
			log.Printf("letter %d log: %v", l.ID, err)
		}
	}
	a.db.log("the letter \"" + l.Subject + "\": " + strconv.Itoa(sent) + " sent, " + strconv.Itoa(failed) + " failed")
}

// ---- stopping letters, from the link in one

type stopData struct {
	Token   string
	Stopped bool
	Done    bool
	Bad     bool
}

func (a *app) stopPage(w http.ResponseWriter, r *http.Request) {
	a.render(w, r, http.StatusOK, "stop", nil, ui.Page{Title: "letters", Path: "~/letters", Width: "narrow",
		Data: stopData{Token: r.URL.Query().Get("t")}})
}

// stopLetters is the button on that page, and the one-click unsubscribe mail apps send.
func (a *app) stopLetters(w http.ResponseWriter, r *http.Request) {
	t := r.URL.Query().Get("t")
	again := r.FormValue("again") == "1"
	u, err := a.db.stopByLink(digest(t), !again)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d := stopData{Token: t, Done: u != nil, Stopped: !again, Bad: u == nil}
	if u != nil {
		who := "someone who never logged in"
		if u.Handle != "" {
			who = "@" + u.Handle
		}
		a.db.log(who + map[bool]string{true: " stopped letters", false: " gets letters again"}[!again])
	}
	code := http.StatusOK
	if u == nil {
		code = http.StatusNotFound
	}
	a.render(w, r, code, "stop", nil, ui.Page{Title: "letters", Path: "~/letters", Width: "narrow", Data: d})
}
