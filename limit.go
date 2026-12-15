package main

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// limiter counts tries per key in memory. One auth container serves the club, so that's enough,
// and a restart forgetting the counts is harmless.
type limiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
}

type rule struct {
	key string
	max int
	per time.Duration
}

func newLimiter() *limiter { return &limiter{hits: map[string][]time.Time{}} }

// take records one try against every rule, or none if any rule is full; it returns how long
// to wait (0 = go ahead).
func (l *limiter) take(now time.Time, rules ...rule) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	var wait time.Duration
	for _, r := range rules {
		recent := l.recent(r.key, now, r.per)
		if len(recent) >= r.max {
			wait = max(wait, recent[0].Add(r.per).Sub(now))
		}
	}
	if wait > 0 {
		return wait
	}
	for _, r := range rules {
		l.hits[r.key] = append(l.hits[r.key], now)
	}
	return 0
}

func (l *limiter) recent(key string, now time.Time, per time.Duration) []time.Time {
	list := l.hits[key]
	for len(list) > 0 && now.Sub(list[0]) >= per {
		list = list[1:]
	}
	l.hits[key] = list
	return list
}

// forget drops keys with nothing in the last day.
func (l *limiter) forget(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, list := range l.hits {
		if len(list) == 0 || now.Sub(list[len(list)-1]) > 24*time.Hour {
			delete(l.hits, k)
		}
	}
}

func minutes(d time.Duration) string {
	m := int(d.Minutes()) + 1
	if m == 1 {
		return "a minute"
	}
	return strconv.Itoa(m) + " minutes"
}

// clientIP is the visitor's address. Only Cloudflare's tunnel reaches Caddy, and Cloudflare sets
// Cf-Connecting-Ip itself; without it (local runs) Caddy's X-Forwarded-For is next best.
func clientIP(r *http.Request) string {
	if ip := r.Header.Get("Cf-Connecting-Ip"); ip != "" {
		return ip
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

// deviceName turns a User-Agent into "Safari on iPhone": enough to recognise your own devices.
func deviceName(ua string) string {
	has := func(s string) bool { return strings.Contains(ua, s) }
	browser := "a browser"
	switch {
	case has("Firefox/") || has("FxiOS/"):
		browser = "Firefox"
	case has("Edg/") || has("EdgiOS/"):
		browser = "Edge"
	case has("Chrome/") || has("CriOS/"):
		browser = "Chrome"
	case has("Safari/"):
		browser = "Safari"
	case has("curl/"):
		return "curl"
	}
	system := "something"
	switch {
	case has("iPhone"):
		system = "iPhone"
	case has("iPad"):
		system = "iPad"
	case has("Android"):
		system = "Android"
	case has("CrOS"):
		system = "ChromeOS"
	case has("Macintosh"):
		system = "Mac"
	case has("Windows"):
		system = "Windows"
	case has("Linux"):
		system = "Linux"
	}
	return browser + " on " + system
}
