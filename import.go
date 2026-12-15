package main

import (
	"bufio"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// importUsers brings in people from the old site: sign-ups (submissions.jsonl) and gallery
// accounts (gallery.db). They get no handle; the first time they log in with the same email,
// the welcome page greets them by name and they pick one. Nobody gets an email.
//
//	docker compose run --rm auth import /data/old/submissions.jsonl /data/old/gallery.db
func importUsers(db *store, files []string) error {
	if len(files) == 0 {
		return fmt.Errorf("usage: auth import submissions.jsonl gallery.db")
	}
	for _, f := range files {
		var people []person
		var err error
		if filepath.Ext(f) == ".db" {
			people, err = galleryUsers(f)
		} else {
			people, err = signups(f)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		added, skipped := 0, 0
		for _, p := range people {
			if !validEmail(p.email) {
				skipped++
				continue
			}
			res, err := db.db.Exec(`INSERT INTO users (email, name, source, created_at) VALUES (?, ?, ?, ?)
				ON CONFLICT DO NOTHING`, p.email, p.name, p.source, p.since.Unix())
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				added++
			} else {
				skipped++
			}
		}
		// counts only: the people in these files never show up in a log
		fmt.Printf("%s: %d imported, %d already here or not a valid email\n", filepath.Base(f), added, skipped)
	}
	return nil
}

type person struct {
	email, name, source string
	since               time.Time
}

func signups(path string) ([]person, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var list []person
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var s struct {
			Email     string `json:"email"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
			CreatedAt string `json:"created_at"`
		}
		if json.Unmarshal(lines.Bytes(), &s) != nil {
			continue
		}
		since, err := time.Parse(time.RFC3339, s.CreatedAt)
		if err != nil {
			since = time.Now()
		}
		list = append(list, person{strings.TrimSpace(s.Email),
			strings.TrimSpace(s.FirstName + " " + s.LastName), "signup", since})
	}
	return list, lines.Err()
}

func galleryUsers(path string) ([]person, error) {
	g, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer g.Close()
	rows, err := g.Query(`SELECT email, name, created_at FROM users WHERE banned = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []person
	for rows.Next() {
		var p person
		var at int64
		if err := rows.Scan(&p.email, &p.name, &at); err != nil {
			return nil, err
		}
		p.source, p.since = "gallery", time.Unix(at, 0)
		list = append(list, p)
	}
	return list, rows.Err()
}

// seedDemo fills an empty database with a few made-up members, so DEMO=1 has something to show.
func seedDemo(db *store) error {
	var n int
	if err := db.db.QueryRow(`SELECT count(*) FROM users`).Scan(&n); err != nil || n > 0 {
		return err
	}
	now := time.Now()
	day := func(d int) int64 { return now.Add(-time.Duration(d) * 24 * time.Hour).Unix() }
	for _, u := range []struct {
		email, handle, name, source string
		joined, seen                int
		banned                      bool
	}{
		{"admin@example.com", "axo", "", "", 120, 0, false},
		{"nyx@example.com", "nyx", "", "signup", 90, 1, false},
		{"moth@example.com", "moth", "", "", 30, 6, false},
		{"pixel@example.com", "", "Pixel Park", "gallery", 60, -1, false},
		{"mallory@example.com", "mallory", "", "", 20, 3, true},
	} {
		var handle, seen, banned any
		if u.handle != "" {
			handle = u.handle
		}
		if u.seen >= 0 {
			seen = day(u.seen)
		}
		if u.banned {
			banned = day(2)
		}
		if _, err := db.db.Exec(`INSERT INTO users (email, handle, name, source, banned_at, created_at, seen_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, u.email, handle, u.name, u.source, banned, day(u.joined), seen); err != nil {
			return err
		}
	}
	for _, line := range []string{"@moth joined", "@axo banned @mallory", "@nyx logged in on Firefox on Linux"} {
		db.log(line)
	}
	return nil
}
