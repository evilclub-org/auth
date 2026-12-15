package main

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	kitmail "github.com/evilclub-org/kit/mail"
)

// Auth and site talk over the internal network, never through Caddy, and both sides need
// INTERNAL_KEY. Events run code written by members, so being on the network isn't enough.

// internal guards an internal endpoint with the shared key.
func (a *app) internal(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Evil-Key")
		if a.key == "" || subtle.ConstantTimeCompare([]byte(got), []byte(a.key)) != 1 {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

type memberJSON struct {
	Handle string    `json:"handle"`
	Role   string    `json:"role"`
	Joined time.Time `json:"joined"`
	Seen   time.Time `json:"seen"`
}

// internalMembers lists members with a handle who aren't banned. No emails: site never needs them.
func (a *app) internalMembers(w http.ResponseWriter, r *http.Request) {
	list, err := a.db.members()
	if err != nil {
		a.fail(w, r, err)
		return
	}
	out := []memberJSON{}
	for _, u := range list {
		if u.Handle != "" && u.Banned.IsZero() {
			out = append(out, memberJSON{u.Handle, a.role(&u), u.Joined, u.Seen})
		}
	}
	writeJSON(w, out)
}

func (a *app) internalActivity(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list, err := a.db.activity(min(max(n, 1), 500))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, list)
}

// internalSend emails members by handle; site decides who and what, auth knows the addresses.
func (a *app) internalSend(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Handles []string `json:"handles"`
		Subject string   `json:"subject"`
		Text    string   `json:"text"`
		Link    string   `json:"link"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || req.Subject == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	res := struct {
		Sent    int      `json:"sent"`
		Failed  []string `json:"failed"`
		Missing []string `json:"missing"`
	}{Failed: []string{}, Missing: []string{}}
	for _, h := range req.Handles {
		u, err := a.db.userByHandle(h)
		if err != nil || u == nil || !u.Banned.IsZero() {
			res.Missing = append(res.Missing, h)
			continue
		}
		m := kitmail.Message{Subject: req.Subject, Paras: strings.Split(req.Text, "\n\n"), SiteURL: a.site,
			Footer: "You get this as a member of evil club. Choose what reaches you on your account page."}
		if req.Link != "" {
			m.Button = &kitmail.Button{Text: "open", URL: a.site + req.Link}
		}
		if err := a.send(u.Email, m); err != nil {
			log.Printf("send to @%s: %v", h, err)
			res.Failed = append(res.Failed, h)
			continue
		}
		res.Sent++
	}
	writeJSON(w, res)
}

// tell lets site know something happened (a member joined, a device logged in). It never
// blocks the visitor: site being down mustn't stop anyone logging in.
func (a *app) tell(path string, body any) {
	if a.key == "" || a.hook == "" {
		return
	}
	go func() {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest("POST", a.hook+path, bytes.NewReader(b))
		req.Header.Set("X-Evil-Key", a.key)
		req.Header.Set("Content-Type", "application/json")
		c := http.Client{Timeout: 5 * time.Second}
		res, err := c.Do(req)
		if err != nil {
			log.Printf("tell site %s: %v", path, err)
			return
		}
		res.Body.Close()
	}()
}

// emailHash lets site match a new member to their old sign-up answers without seeing the address.
func emailHash(email string) string {
	h := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(h[:])
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// loginNote is the line under the login form, edited in site's admin. It's cached for a minute,
// and a site that's down just means no note.
func (a *app) loginNote() string {
	a.noteMu.Lock()
	defer a.noteMu.Unlock()
	if time.Since(a.noteAt) < time.Minute || a.key == "" || a.hook == "" {
		return a.note
	}
	a.noteAt = time.Now()
	req, _ := http.NewRequest("GET", a.hook+"/_site/text/login", nil)
	req.Header.Set("X-Evil-Key", a.key)
	c := http.Client{Timeout: 2 * time.Second}
	res, err := c.Do(req)
	if err != nil {
		return a.note
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		a.note = strings.TrimSpace(string(b))
	}
	return a.note
}
