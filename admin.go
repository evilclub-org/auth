package main

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/evilclub-org/kit/evil"
	"github.com/evilclub-org/kit/ui"
)

var adminSide = []ui.Link{
	{Text: "members", Href: "/admin/members", Key: "1"},
	{Text: "activity", Href: "/admin/activity", Key: "2"},
}

type memberRow struct {
	user
	Role  string
	Fixed bool // admin through ADMIN_EMAILS: the page can't change them
	You   bool
}

func (a *app) membersPage(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	list, err := a.db.members()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	rows := make([]memberRow, 0, len(list))
	for _, u := range list {
		rows = append(rows, memberRow{u, a.role(&u), a.admins[strings.ToLower(u.Email)], u.ID == me.ID})
	}
	a.render(w, r, http.StatusOK, "members", me, ui.Page{Title: "members · admin", Path: "~/admin/members",
		Side: adminSide, Current: "members", Width: "wide", Refresh: true, Status: a.memberStatus(r), Data: rows})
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

func (a *app) activityPage(w http.ResponseWriter, r *http.Request, me *user, _ int64) {
	list, err := a.db.activity(200)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	a.render(w, r, http.StatusOK, "activity", me, ui.Page{Title: "activity · admin", Path: "~/admin/activity",
		Side: adminSide, Current: "activity", Width: "wide", Refresh: true, Data: list})
}
