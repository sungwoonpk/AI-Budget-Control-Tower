// Package mail sends the few emails the product needs. In the local stack they go to a mail catcher.
package mail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"net/smtp"
	"strings"
	"sync"
	"time"
)

// Message is a plain text email.
type Message struct {
	To      string
	Subject string
	Body    string
}

// Sender delivers a message.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// SMTP sends through a server such as the mail catcher in the local stack. It does not use authentication or TLS;
// it is for a trusted local relay.
type SMTP struct {
	Addr string // host:port
	From string // address only, for example "tower@example.test"
	Name string // display name
}

// Send delivers the message.
func (s SMTP) Send(ctx context.Context, m Message) error {
	raw, err := s.format(m, time.Now())
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- smtp.SendMail(s.Addr, nil, s.From, []string{m.To}, raw) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s SMTP) format(m Message, now time.Time) ([]byte, error) {
	to, err := mail.ParseAddress(m.To)
	if err != nil || to.Address != m.To {
		return nil, fmt.Errorf("mail: %q is not a plain email address", m.To)
	}
	if strings.ContainsAny(m.Subject, "\r\n") || strings.ContainsAny(s.Name, "\r\n") {
		return nil, errors.New("mail: header values cannot contain line breaks")
	}
	from := mail.Address{Name: s.Name, Address: s.From}
	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", from.String())
	fmt.Fprintf(&b, "To: %s\r\n", m.To)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", m.Subject))
	fmt.Fprintf(&b, "Date: %s\r\n", now.UTC().Format(time.RFC1123Z))
	b.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n")
	w := quotedprintable.NewWriter(&b)
	if _, err := w.Write([]byte(m.Body)); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Log writes the message to the log instead of sending it. A sign-in link in a log is a credential, so this is for a
// developer's machine only and the server refuses it unless asked.
type Log struct{ Logger *slog.Logger }

// Send logs the message.
func (l Log) Send(_ context.Context, m Message) error {
	l.Logger.Info("email (not sent)", "to", m.To, "subject", m.Subject, "body", m.Body)
	return nil
}

// Memory keeps messages in memory for tests.
type Memory struct {
	mu   sync.Mutex
	sent []Message
}

// Send records the message.
func (m *Memory) Send(_ context.Context, msg Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, msg)
	return nil
}

// Sent returns the messages so far.
func (m *Memory) Sent() []Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Message(nil), m.sent...)
}
