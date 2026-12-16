package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	sessionLife = 90 * 24 * time.Hour // since last seen; every visit pushes it back
	linkLife    = 20 * time.Minute
	deviceLife  = 10 * time.Minute // "log in another device" links
	deleteGrace = 14 * 24 * time.Hour
)

// Secrets (session cookies, login links, API tokens) are random; only their SHA-256 is stored,
// so a copy of the database logs nobody in.
const schema = `
CREATE TABLE IF NOT EXISTS users (
  id         INTEGER PRIMARY KEY,
  email      TEXT NOT NULL UNIQUE COLLATE NOCASE,
  handle     TEXT UNIQUE COLLATE NOCASE,    -- NULL until they pick one
  name       TEXT NOT NULL DEFAULT '',      -- from an old sign-up; only used to suggest a handle
  source     TEXT NOT NULL DEFAULT '',      -- '' joined here; 'signup' or 'gallery' if imported
  role       TEXT NOT NULL DEFAULT 'member',
  banned_at  INTEGER,
  delete_at  INTEGER,                       -- they asked to leave; gone at this time
  created_at INTEGER NOT NULL,
  seen_at    INTEGER
);
CREATE TABLE IF NOT EXISTS links (
  hash       BLOB PRIMARY KEY,
  email      TEXT NOT NULL,
  user_id    INTEGER REFERENCES users(id) ON DELETE CASCADE, -- set for another-device links
  next       TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  used_at    INTEGER
);
CREATE TABLE IF NOT EXISTS sessions (
  id         INTEGER PRIMARY KEY,
  hash       BLOB NOT NULL UNIQUE,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  device     TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  seen_at    INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tokens (
  id         INTEGER PRIMARY KEY,
  hash       BLOB NOT NULL UNIQUE,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  name       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  used_at    INTEGER
);
CREATE TABLE IF NOT EXISTS activity (
  id   INTEGER PRIMARY KEY,
  at   INTEGER NOT NULL,
  what TEXT NOT NULL
);`

type store struct {
	db  *sql.DB
	now func() time.Time // tests move the clock
}

func openStore(path string) (*store, error) {
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=temp_store(memory)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // one writer, no "database is locked"; the club is small
	if _, err := db.Exec(schema + letterSchema + diarySchema); err != nil {
		db.Close()
		return nil, err
	}
	return &store{db: db, now: time.Now}, nil
}

type user struct {
	ID       int64
	Email    string
	Handle   string // "" until chosen
	Name     string
	Source   string
	Role     string
	Banned   time.Time // zero unless banned
	Deleting time.Time // zero unless they asked to leave
	Joined   time.Time
	Seen     time.Time
}

type session struct {
	ID         int64
	Device     string
	Created    time.Time
	Seen       time.Time
	ThisDevice bool
}

type token struct {
	ID      int64
	Name    string
	Created time.Time
	Used    time.Time
}

type link struct {
	Email   string
	UserID  int64 // another-device links only
	Next    string
	Expires time.Time
	Used    time.Time
}

type entry struct {
	At   time.Time `json:"at"`
	What string    `json:"what"`
}

var errTaken = errors.New("handle taken")

// secret returns a new random secret and the hash that gets stored.
func secret(prefix string) (string, []byte) {
	s := prefix + strings.ToLower(rand.Text()) // 128 random bits
	return s, digest(s)
}

func digest(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }

const userCols = `u.id, u.email, coalesce(u.handle, ''), u.name, u.source, u.role,
	u.banned_at, u.delete_at, u.created_at, u.seen_at`

// scanUser reads userCols after any extra columns the query put first.
func scanUser(row interface{ Scan(...any) error }, extra ...any) (*user, error) {
	var u user
	var banned, deleting, seen sql.NullInt64
	var joined int64
	err := row.Scan(append(extra, &u.ID, &u.Email, &u.Handle, &u.Name, &u.Source, &u.Role,
		&banned, &deleting, &joined, &seen)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	u.Banned, u.Deleting, u.Joined, u.Seen = when(banned), when(deleting), time.Unix(joined, 0), when(seen)
	return &u, err
}

func when(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.Unix(v.Int64, 0)
}

// ---- users

func (s *store) userByEmail(email string) (*user, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.email = ?`, email))
}

func (s *store) userByHandle(handle string) (*user, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.handle = ?`, handle))
}

func (s *store) userByID(id int64) (*user, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u WHERE u.id = ?`, id))
}

// account returns the user for email, making one if this is their first login.
func (s *store) account(email string) (*user, error) {
	_, err := s.db.Exec(`INSERT INTO users (email, created_at) VALUES (?, ?) ON CONFLICT DO NOTHING`,
		email, s.now().Unix())
	if err != nil {
		return nil, err
	}
	return s.userByEmail(email)
}

// setHandle gives a user without a handle their handle. It can't be changed afterwards: other
// apps and old links know members by it.
func (s *store) setHandle(id int64, handle string) error {
	_, err := s.db.Exec(`UPDATE users SET handle = ? WHERE id = ? AND handle IS NULL`, handle, id)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return errTaken
	}
	return err
}

func (s *store) handleFree(handle string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM users WHERE handle = ?`, handle).Scan(&n)
	return n == 0, err
}

// members lists everyone, newest first.
func (s *store) members() ([]user, error) {
	rows, err := s.db.Query(`SELECT ` + userCols + ` FROM users u ORDER BY u.created_at DESC, u.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []user{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, *u)
	}
	return list, rows.Err()
}

func (s *store) setRole(id int64, role string) error {
	_, err := s.db.Exec(`UPDATE users SET role = ? WHERE id = ?`, role, id)
	return err
}

// ban logs the user out everywhere and stops their tokens, in one step.
func (s *store) ban(id int64) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE users SET banned_at = ? WHERE id = ?`, s.now().Unix(), id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.Exec(`DELETE FROM tokens WHERE user_id = ?`, id)
		return err
	})
}

func (s *store) unban(id int64) error {
	_, err := s.db.Exec(`UPDATE users SET banned_at = NULL WHERE id = ?`, id)
	return err
}

// leave schedules the account for deletion; stay takes that back.
func (s *store) leave(id int64) error {
	_, err := s.db.Exec(`UPDATE users SET delete_at = ? WHERE id = ?`, s.now().Add(deleteGrace).Unix(), id)
	return err
}

func (s *store) stay(id int64) error {
	_, err := s.db.Exec(`UPDATE users SET delete_at = NULL WHERE id = ?`, id)
	return err
}

// ---- login links

func (s *store) newLink(email string, userID int64, next string, life time.Duration) (string, error) {
	tok, hash := secret("")
	var uid any
	if userID != 0 {
		uid = userID
	}
	_, err := s.db.Exec(`INSERT INTO links (hash, email, user_id, next, expires_at) VALUES (?, ?, ?, ?, ?)`,
		hash, email, uid, next, s.now().Add(life).Unix())
	return tok, err
}

// peekLink looks a link up without using it; nil when there is no such link.
func (s *store) peekLink(tok string) (*link, error) {
	var l link
	var uid, used sql.NullInt64
	var exp int64
	err := s.db.QueryRow(`SELECT email, user_id, next, expires_at, used_at FROM links WHERE hash = ?`,
		digest(tok)).Scan(&l.Email, &uid, &l.Next, &exp, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	l.UserID, l.Expires, l.Used = uid.Int64, time.Unix(exp, 0), when(used)
	return &l, err
}

// useLink marks a link used and returns it, or nil if it was used, expired or never existed.
// The check and the mark are one statement, so two clicks can't both log in.
func (s *store) useLink(tok string) (*link, error) {
	var l link
	var uid sql.NullInt64
	now := s.now().Unix()
	err := s.db.QueryRow(`UPDATE links SET used_at = ? WHERE hash = ? AND used_at IS NULL AND expires_at > ?
		RETURNING email, user_id, next`, now, digest(tok), now).Scan(&l.Email, &uid, &l.Next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	l.UserID = uid.Int64
	return &l, err
}

// ---- sessions

func (s *store) newSession(userID int64, device string) (string, error) {
	tok, hash := secret("")
	now := s.now()
	_, err := s.db.Exec(`INSERT INTO sessions (hash, user_id, device, created_at, seen_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`, hash, userID, device, now.Unix(), now.Unix(), now.Add(sessionLife).Unix())
	if err == nil {
		_, err = s.db.Exec(`UPDATE users SET seen_at = ? WHERE id = ?`, now.Unix(), userID)
	}
	return tok, err
}

// session returns who a session cookie belongs to, and the session's id. It pushes the expiry
// back at most once an hour, so a busy page doesn't write on every request.
func (s *store) session(tok string) (*user, int64, error) {
	now := s.now()
	var id, seen int64
	u, err := scanUser(s.db.QueryRow(`SELECT s.id, s.seen_at, `+userCols+`
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.hash = ? AND s.expires_at > ? AND u.banned_at IS NULL`, digest(tok), now.Unix()), &id, &seen)
	if u == nil || err != nil {
		return nil, 0, err
	}
	if now.Unix()-seen > 3600 {
		s.db.Exec(`UPDATE sessions SET seen_at = ?, expires_at = ? WHERE id = ?`,
			now.Unix(), now.Add(sessionLife).Unix(), id)
		s.db.Exec(`UPDATE users SET seen_at = ? WHERE id = ?`, now.Unix(), u.ID)
	}
	return u, id, nil
}

func (s *store) sessions(userID, current int64) ([]session, error) {
	rows, err := s.db.Query(`SELECT id, device, created_at, seen_at FROM sessions
		WHERE user_id = ? AND expires_at > ? ORDER BY seen_at DESC`, userID, s.now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []session{}
	for rows.Next() {
		var x session
		var created, seen int64
		if err := rows.Scan(&x.ID, &x.Device, &created, &seen); err != nil {
			return nil, err
		}
		x.Created, x.Seen, x.ThisDevice = time.Unix(created, 0), time.Unix(seen, 0), x.ID == current
		list = append(list, x)
	}
	return list, rows.Err()
}

// endSession logs one device out. userID keeps members to their own devices.
func (s *store) endSession(userID, id int64) error {
	_, err := s.db.Exec(`DELETE FROM sessions WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

// ---- API tokens, for scripts

func (s *store) newToken(userID int64, name string) (string, error) {
	tok, hash := secret("evil_")
	_, err := s.db.Exec(`INSERT INTO tokens (hash, user_id, name, created_at) VALUES (?, ?, ?, ?)`,
		hash, userID, name, s.now().Unix())
	return tok, err
}

func (s *store) tokenUser(tok string) (*user, error) {
	var id int64
	var used sql.NullInt64
	u, err := scanUser(s.db.QueryRow(`SELECT t.id, t.used_at, `+userCols+`
		FROM tokens t JOIN users u ON u.id = t.user_id
		WHERE t.hash = ? AND u.banned_at IS NULL`, digest(tok)), &id, &used)
	if u != nil && s.now().Unix()-used.Int64 > 3600 {
		s.db.Exec(`UPDATE tokens SET used_at = ? WHERE id = ?`, s.now().Unix(), id)
	}
	return u, err
}

func (s *store) tokens(userID int64) ([]token, error) {
	rows, err := s.db.Query(`SELECT id, name, created_at, used_at FROM tokens
		WHERE user_id = ? ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []token{}
	for rows.Next() {
		var t token
		var created int64
		var used sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Name, &created, &used); err != nil {
			return nil, err
		}
		t.Created, t.Used = time.Unix(created, 0), when(used)
		list = append(list, t)
	}
	return list, rows.Err()
}

func (s *store) deleteToken(userID, id int64) error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE id = ? AND user_id = ?`, id, userID)
	return err
}

// ---- activity

func (s *store) log(what string) {
	s.db.Exec(`INSERT INTO activity (at, what) VALUES (?, ?)`, s.now().Unix(), what)
}

func (s *store) activity(limit int) ([]entry, error) {
	rows, err := s.db.Query(`SELECT at, what FROM activity ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []entry{}
	for rows.Next() {
		var e entry
		var at int64
		if err := rows.Scan(&at, &e.What); err != nil {
			return nil, err
		}
		e.At = time.Unix(at, 0)
		list = append(list, e)
	}
	return list, rows.Err()
}

// ---- upkeep

// sweep deletes what has run out: sessions, day-old links, and accounts whose grace period is over.
// sweep deletes what ran out, and returns the handles of accounts it deleted.
func (s *store) sweep() ([]string, error) {
	now := s.now().Unix()
	rows, err := s.db.Query(`SELECT coalesce(handle, email) FROM users WHERE delete_at <= ?`, now)
	if err != nil {
		return nil, err
	}
	var gone, handles []string
	for rows.Next() {
		var who string
		rows.Scan(&who)
		gone = append(gone, who)
	}
	rows.Close()
	for _, q := range []string{
		`DELETE FROM sessions WHERE expires_at <= ?`,
		`DELETE FROM links WHERE expires_at <= ? - 86400`,
		`DELETE FROM users WHERE delete_at <= ?`,
	} {
		if _, err := s.db.Exec(q, now); err != nil {
			return nil, err
		}
	}
	for _, who := range gone {
		if strings.Contains(who, "@") {
			who = "an unnamed account" // never write an email into the log
		} else {
			handles = append(handles, who)
			who = "@" + who
		}
		s.log(who + " was deleted, as they asked")
	}
	return handles, nil
}

func (s *store) tx(f func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
