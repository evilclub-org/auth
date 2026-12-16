package main

import (
	"database/sql"
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"time"

	"github.com/evilclub-org/kit/ui"
)

// The diary: letters that went out, shown on the site at /diary for anyone, chosen one by
// one in admin. No names or addresses: {first} reads "there", and the footer is left off.

const diarySchema = `
CREATE TABLE IF NOT EXISTS letter_diary (       -- a row = shown at /diary
  letter_id INTEGER PRIMARY KEY REFERENCES letters(id) ON DELETE CASCADE,
  at        INTEGER NOT NULL
);`

type diaryEntry struct {
	ID                 int64
	Subject, Preheader string
	Body               string
	Sent               time.Time // the first email that went out
}

// diary lists the letters in it that have gone to someone, newest first; with id, just that one.
func (s *store) diary(id int64) ([]diaryEntry, error) {
	q := `SELECT l.id, l.subject, l.preheader, l.body, min(x.at)
	  FROM letters l JOIN letter_diary d ON d.letter_id = l.id
	  JOIN letter_sends x ON x.letter_id = l.id AND x.err = ''`
	args := []any{}
	if id > 0 {
		q += ` WHERE l.id = ?`
		args = append(args, id)
	}
	rows, err := s.db.Query(q+` GROUP BY l.id ORDER BY min(x.at) DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []diaryEntry{}
	for rows.Next() {
		var e diaryEntry
		var at int64
		if err := rows.Scan(&e.ID, &e.Subject, &e.Preheader, &e.Body, &at); err != nil {
			return nil, err
		}
		e.Sent = time.Unix(at, 0)
		list = append(list, e)
	}
	return list, rows.Err()
}

func (s *store) inDiary(id int64) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT 1 FROM letter_diary WHERE letter_id = ?`, id).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *store) setDiary(id int64, on bool) error {
	if !on {
		_, err := s.db.Exec(`DELETE FROM letter_diary WHERE letter_id = ?`, id)
		return err
	}
	_, err := s.db.Exec(`INSERT INTO letter_diary (letter_id, at) VALUES (?, ?) ON CONFLICT DO NOTHING`, id, s.now().Unix())
	return err
}

// ---- public pages

type diaryData struct {
	Entries []diaryEntry
	E       diaryEntry
	Blocks  []template.HTML
}

func (a *app) diaryPage(w http.ResponseWriter, r *http.Request) {
	me, _ := a.visitor(r)
	list, err := a.db.diary(0)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "diary", me, ui.Page{Title: "diary", Path: "~/diary", Data: diaryData{Entries: list}})
}

func (a *app) diaryLetter(w http.ResponseWriter, r *http.Request) {
	me, _ := a.visitor(r)
	list, err := a.db.diary(pathID(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if len(list) == 0 {
		a.ui.Error(w, r, http.StatusNotFound, a.page(me, ui.Page{}))
		return
	}
	e := list[0]
	base := "/diary/" + strconv.FormatInt(e.ID, 10) + "/"
	m := a.letterMail(&letter{Subject: e.Subject, Preheader: e.Preheader, Body: e.Body}, &user{Name: "there"}, "",
		func(n string) string { return base + n })
	a.render(w, r, http.StatusOK, "diary-letter", me, ui.Page{Title: e.Subject + " · diary", Path: "~/diary/" + strconv.FormatInt(e.ID, 10),
		Data: diaryData{E: e, Blocks: m.Blocks()}})
}

// diaryPic serves a picture of a letter in the diary, to anyone.
func (a *app) diaryPic(w http.ResponseWriter, r *http.Request) {
	id := pathID(r)
	ok, err := a.db.inDiary(id)
	var p *pic
	if err == nil && ok {
		p, err = a.db.letterPic(id, r.PathValue("name"))
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	if p == nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", p.Type)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(p.Data)
}

// diaryToggle puts a letter in the diary or takes it out (admin, on the letter's page).
func (a *app) diaryToggle(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	id := pathID(r)
	on := r.FormValue("on") == "1"
	if err := a.db.setDiary(id, on); err != nil {
		a.fail(w, r, err)
		return
	}
	what := "took a letter out of the diary"
	if on {
		what = "put a letter in the diary"
	}
	a.db.log("@" + me.Handle + " " + what)
	back(w, r, "/admin/letters/"+strconv.FormatInt(id, 10)+"?did=diary")
}
