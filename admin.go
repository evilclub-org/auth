package main

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

// adminSide is the club's one admin menu. Members live here in auth; every other section is
// site's. Both apps draw the same list, so admins never notice the seam.
var adminSide = []ui.Link{
	{Text: "overview", Href: "/admin", Key: "1"},
	{Text: "members", Href: "/admin/members", Key: "2"},
	{Text: "sign-ups", Href: "/admin/signups", Key: "3"},
	{Text: "events", Href: "/admin/events", Key: "4"},
	{Text: "quests", Href: "/admin/quests", Key: "5"},
	{Text: "awards", Href: "/admin/awards", Key: "6"},
	{Text: "notify", Href: "/admin/notify", Key: "7"},
	{Text: "letters", Href: "/admin/letters"},
	{Text: "site text", Href: "/admin/text", Key: "8"},
	{Text: "settings", Href: "/admin/settings", Key: "9"},
	{Text: "activity", Href: "/admin/activity", Key: "0"},
}

type memberRow struct {
	user
	Role  string
	Fixed bool // admin through ADMIN_EMAILS: the page can't change them
	You   bool
}

type membersData struct {
	Rows  []memberRow
	Total int
	Find  ui.Field
}

func (a *app) membersPage(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	list, err := a.db.members()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	d := membersData{Total: len(list), Rows: []memberRow{}, Find: ui.Field{Name: "q", Type: "search", Value: q,
		Label: "find", Placeholder: "grep handle or email", Key: "/", Autocomplete: "off"}}
	for _, u := range list {
		if q == "" || strings.Contains(strings.ToLower(u.Handle+" "+u.Email), q) {
			d.Rows = append(d.Rows, memberRow{u, a.role(&u), a.admins[strings.ToLower(u.Email)], u.ID == me.ID})
		}
	}
	a.render(w, r, http.StatusOK, "members", me, ui.Page{Title: "members · admin", Path: "~/admin/members",
		Side: adminSide, Current: "members", Width: "wide", Status: a.memberStatus(r), Data: d})
}

// membersCSV is the member list for a spreadsheet. Admin-only, and it holds emails, so no-store.
func (a *app) membersCSV(w http.ResponseWriter, r *http.Request, _ *user, _ int64) {
	list, err := a.db.members()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="evilclub-members.csv"`)
	c := csv.NewWriter(w)
	c.Write([]string{"handle", "email", "role", "joined", "last seen", "banned", "leaving"})
	for _, u := range list {
		c.Write([]string{u.Handle, csvSafe(u.Email), a.role(&u), day(u.Joined), day(u.Seen), day(u.Banned), day(u.Deleting)})
	}
	c.Flush()
}

func day(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02")
}

// csvSafe stops a spreadsheet from running a cell as a formula.
func csvSafe(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// memberStatus says what the last action did, with the action that undoes it.
func (a *app) memberStatus(r *http.Request) *ui.Status {
	q := r.URL.Query()
	id, _ := strconv.ParseInt(q.Get("id"), 10, 64)
	u, _ := a.db.userByID(id)
	if u == nil {
		return nil
	}
	who := "@" + u.Handle
	if u.Handle == "" {
		who = u.Email
	}
	undo := "/admin/members/" + strconv.FormatInt(id, 10) + "/"
	switch q.Get("did") {
	case "ban":
		return &ui.Status{Text: "banned " + who + " and logged them out everywhere", Undo: undo + "unban"}
	case "unban":
		return &ui.Status{Text: "unbanned " + who + "; they can log in again"}
	case "admin":
		return &ui.Status{Text: who + " is an admin now", Undo: undo + "member"}
	case "member":
		return &ui.Status{Text: who + " is a member now", Undo: undo + "admin"}
	}
	return nil
}

// memberDo bans, unbans, or changes a role. Admins can't ban or demote themselves (that's how
// a club locks itself out), nor anyone made admin by ADMIN_EMAILS.
func (a *app) memberDo(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	u, err := a.db.userByID(pathID(r))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	do := r.PathValue("do")
	if u == nil || (do != "ban" && do != "unban" && do != "admin" && do != "member") {
		a.ui.Error(w, r, http.StatusNotFound, a.page(me, ui.Page{}))
		return
	}
	if (do == "ban" || do == "member") && (u.ID == me.ID || a.admins[strings.ToLower(u.Email)]) {
		a.ui.Error(w, r, http.StatusForbidden, a.page(me, ui.Page{Data: ui.ErrorInfo{
			Title: "not that one", Text: "You can't ban or demote yourself, or an admin set in ADMIN_EMAILS."}}))
		return
	}
	switch do {
	case "ban":
		err = a.db.ban(u.ID)
	case "unban":
		err = a.db.unban(u.ID)
	case "admin":
		err = a.db.setRole(u.ID, evil.RoleAdmin)
	case "member":
		err = a.db.setRole(u.ID, evil.RoleMember)
	}
	if err != nil {
		a.fail(w, r, err)
		return
	}
	who := "@" + u.Handle
	if u.Handle == "" {
		who = "an account with no handle yet"
	}
	a.db.log("@" + me.Handle + " " + map[string]string{
		"ban": "banned ", "unban": "unbanned ", "admin": "made an admin: ", "member": "made a member: ",
	}[do] + who)
	back(w, r, "/admin/members?did="+do+"&id="+strconv.FormatInt(u.ID, 10))
}
