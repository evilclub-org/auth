package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/evilclub-org/kit/ui"
)

type meData struct {
	User      *user
	Role      string
	Devices   []session
	Tokens    []token
	TokenName ui.Field
	NewToken  string // shown once, right after it's made
	NewLink   string // a "log in another device" link, shown once
}

func (a *app) mePage(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
	var st *ui.Status
	switch r.URL.Query().Get("done") {
	case "device":
		st = &ui.Status{Text: "logged that device out"}
	case "token":
		st = &ui.Status{Text: "token deleted; scripts using it stop working now"}
	case "leaving":
		st = &ui.Status{Text: "your account goes on " + u.Deleting.Format("2006-01-02"), Undo: "/me/stay"}
	case "staying":
		st = &ui.Status{Text: "you're staying"}
	}
	a.showMe(w, r, http.StatusOK, u, sid, meData{}, st)
}

func (a *app) showMe(w http.ResponseWriter, r *http.Request, code int, u *user, sid int64, d meData, st *ui.Status) {
	var err error
	if d.Devices, err = a.db.sessions(u.ID, sid); err == nil {
		d.Tokens, err = a.db.tokens(u.ID)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	d.User, d.Role = u, a.role(u)
	d.TokenName.Name, d.TokenName.Label, d.TokenName.Placeholder = "name", "name it", "backup script"
	d.TokenName.Required, d.TokenName.Autocomplete = true, "off"
	a.render(w, r, code, "me", u, ui.Page{Title: "@" + u.Handle + " · evil club", Path: "~/me", Side: meSide, Current: "account", Status: st, Data: d})
}

// deviceLink makes a login link for this account, to open on a phone or another computer.
func (a *app) deviceLink(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
	tok, err := a.db.newLink(u.Email, u.ID, "/", deviceLife)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.showMe(w, r, http.StatusOK, u, sid, meData{NewLink: a.site + "/login/link?t=" + tok}, nil)
}

func (a *app) endDevice(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
	id := pathID(r)
	if err := a.db.endSession(u.ID, id); err != nil {
		a.fail(w, r, err)
		return
	}
	if id == sid {
		a.setCookie(w, "")
		back(w, r, "/")
		return
	}
	back(w, r, "/me?done=device")
}

func (a *app) addToken(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > 40 {
		d := meData{}
		d.TokenName.Value, d.TokenName.Err = name, "Give it a name of up to 40 characters."
		a.showMe(w, r, http.StatusBadRequest, u, sid, d, nil)
		return
	}
	tok, err := a.db.newToken(u.ID, name)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.db.log("@" + u.Handle + " made an API token")
	a.showMe(w, r, http.StatusOK, u, sid, meData{NewToken: tok}, nil)
}

func (a *app) dropToken(w http.ResponseWriter, r *http.Request, u *user, _ int64) {
	if err := a.db.deleteToken(u.ID, pathID(r)); err != nil {
		a.fail(w, r, err)
		return
	}
	back(w, r, "/me?done=token")
}

// export is everything auth knows about the member, as a JSON download.
func (a *app) export(w http.ResponseWriter, r *http.Request, u *user, sid int64) {
	devices, err := a.db.sessions(u.ID, sid)
	tokens, err2 := a.db.tokens(u.ID)
	if err = errors.Join(err, err2); err != nil {
		a.fail(w, r, err)
		return
	}
	type device struct {
		Device   string    `json:"device"`
		LoggedIn time.Time `json:"logged_in"`
		LastSeen time.Time `json:"last_seen"`
	}
	type tok struct {
		Name     string     `json:"name"`
		Created  time.Time  `json:"created"`
		LastUsed *time.Time `json:"last_used"`
	}
	out := struct {
		Email   string    `json:"email"`
		Handle  string    `json:"handle"`
		Role    string    `json:"role"`
		Joined  time.Time `json:"joined"`
		Devices []device  `json:"devices"`
		Tokens  []tok     `json:"tokens"`
	}{Email: u.Email, Handle: u.Handle, Role: a.role(u), Joined: u.Joined, Devices: []device{}, Tokens: []tok{}}
	for _, d := range devices {
		out.Devices = append(out.Devices, device{d.Device, d.Created, d.Seen})
	}
	for _, t := range tokens {
		x := tok{Name: t.Name, Created: t.Created}
		if !t.Used.IsZero() {
			x.LastUsed = &t.Used
		}
		out.Tokens = append(out.Tokens, x)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="evilclub-`+u.Handle+`.json"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(out)
}

// leave deletes the account after 14 days, so a change of heart costs nothing; stay undoes it.
func (a *app) leave(w http.ResponseWriter, r *http.Request, u *user, _ int64) {
	if err := a.db.leave(u.ID); err != nil {
		a.fail(w, r, err)
		return
	}
	a.db.log("@" + u.Handle + " asked to leave")
	back(w, r, "/me?done=leaving")
}

func (a *app) stay(w http.ResponseWriter, r *http.Request, u *user, _ int64) {
	if err := a.db.stay(u.ID); err != nil {
		a.fail(w, r, err)
		return
	}
	a.db.log("@" + u.Handle + " is staying")
	back(w, r, "/me?done=staying")
}

// meSide is a member's own menu. Account is auth's; the rest are site's pages, so the two
// apps keep the same list.
var meSide = []ui.Link{
	{Text: "account", Href: "/me", Key: "a"},
	{Text: "profile", Href: "/me/profile", Key: "p"},
	{Text: "notifications", Href: "/me/notify", Key: "n"},
	{Text: "become-evil", Href: "/become-evil", Key: "b"},
}
