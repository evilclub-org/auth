package main

import (
	"crypto/rand"
	"crypto/tls"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"github.com/evilclub-org/kit/evil"
	kitmail "github.com/evilclub-org/kit/mail"
)

type smtpConfig struct {
	host, user, pass, from string
	port                   int
}

func smtpFromEnv() smtpConfig {
	port, _ := strconv.Atoi(evil.Env("SMTP_PORT", "465"))
	user := evil.Env("SMTP_USER", "")
	return smtpConfig{
		host: evil.Env("SMTP_HOST", "smtp.purelymail.com"),
		port: port,
		user: user,
		pass: evil.Env("SMTP_PASS", ""),
		from: evil.Env("MAIL_FROM", user),
	}
}

// send delivers one message: implicit TLS on port 465, STARTTLS on any other port.
// Never plain text: the message is a login link.
func (c smtpConfig) send(to string, m kitmail.Message) error {
	html, err := m.HTML()
	if err != nil {
		return err
	}
	body := build(c.from, to, m.Subject, m.Text(), html)

	addr := net.JoinHostPort(c.host, strconv.Itoa(c.port))
	tlsCfg := &tls.Config{ServerName: c.host, MinVersion: tls.VersionTLS12}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	if c.port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp dial: %w", err)
	}
	conn.SetDeadline(time.Now().Add(30 * time.Second))
	client, err := smtp.NewClient(conn, c.host)
	if err != nil {
		conn.Close()
		return err
	}
	defer client.Close()
	if c.port != 465 {
		if err := client.StartTLS(tlsCfg); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}
	if err := client.Auth(smtp.PlainAuth("", c.user, c.pass, c.host)); err != nil {
		return fmt.Errorf("smtp login: %w", err)
	}
	if err := client.Mail(c.from); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	wc, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := wc.Write(body); err != nil {
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return client.Quit()
}

// build writes the message: plain text first, then HTML, both quoted-printable with CRLF lines.
// Header values come from code or a checked address, and lose any line breaks regardless.
func build(from, to, subject, text, html string) []byte {
	flat := strings.NewReplacer("\r", "", "\n", " ").Replace
	sender := (&mail.Address{Name: "evil club", Address: from}).String()
	boundary := "evil-" + rand.Text()

	var b strings.Builder
	for _, h := range [][2]string{
		{"From", sender},
		{"To", flat(to)},
		{"Subject", mime.QEncoding.Encode("utf-8", flat(subject))},
		{"Date", time.Now().Format(time.RFC1123Z)},
		{"Message-ID", "<" + rand.Text() + "@" + from[strings.LastIndexByte(from, '@')+1:] + ">"},
		{"MIME-Version", "1.0"},
		{"Content-Type", `multipart/alternative; boundary="` + boundary + `"`},
	} {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	for _, part := range [][2]string{{"text/plain", text}, {"text/html", html}} {
		b.WriteString("\r\n--" + boundary + "\r\nContent-Type: " + part[0] + "; charset=utf-8\r\n")
		b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		qp := quotedprintable.NewWriter(&b)
		qp.Write([]byte(strings.ReplaceAll(strings.ReplaceAll(part[1], "\r\n", "\n"), "\n", "\r\n")))
		qp.Close()
	}
	b.WriteString("\r\n--" + boundary + "--\r\n")
	return []byte(b.String())
}
