package mail

import (
	"bufio"
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"
)

func TestFormatRefusesInjectionAndEncodesNonASCII(t *testing.T) {
	s := SMTP{Addr: "x:1", From: "tower@example.test", Name: "Tower"}
	for _, m := range []Message{
		{To: "a@b.test\r\nBcc: evil@x.test", Subject: "s", Body: "b"},
		{To: "Evil <evil@x.test>", Subject: "s", Body: "b"},
		{To: "a@b.test", Subject: "hi\r\nBcc: evil@x.test", Body: "b"},
	} {
		if _, err := s.format(m, time.Now()); err == nil {
			t.Errorf("accepted %+v", m)
		}
	}
	raw, err := s.format(Message{To: "a@b.test", Subject: "Café Müller", Body: "Hello é\nline"}, time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{"From: \"Tower\" <tower@example.test>\r\n", "To: a@b.test\r\n", "Subject: =?utf-8?q?Caf=C3=A9_M=C3=BCller?=\r\n",
		"Date: Wed, 09 Dec 2026 09:00:00 +0000\r\n", "Content-Transfer-Encoding: quoted-printable", "Hello =C3=A9"} {
		if !strings.Contains(got, want) {
			t.Errorf("message lacks %q:\n%s", want, got)
		}
	}
}

// A tiny SMTP server proves the message really goes over the wire.
func TestSMTPDelivers(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		write := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		write("220 test")
		var data strings.Builder
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case inData && line == ".":
				inData = false
				write("250 ok")
				got <- data.String()
			case inData:
				data.WriteString(line + "\n")
			case strings.HasPrefix(line, "EHLO"), strings.HasPrefix(line, "HELO"):
				write("250 test")
			case strings.HasPrefix(line, "DATA"):
				inData = true
				write("354 go")
			case strings.HasPrefix(line, "QUIT"):
				write("221 bye")
				return
			default:
				write("250 ok")
			}
		}
	}()
	s := SMTP{Addr: ln.Addr().String(), From: "tower@example.test", Name: "Tower"}
	if err := s.Send(t.Context(), Message{To: "ann@acme.test", Subject: "Your sign-in link", Body: "Open this link."}); err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-got:
		if !strings.Contains(body, "Subject: Your sign-in link") || !strings.Contains(body, "Open this link.") {
			t.Errorf("server received:\n%s", body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server never received the message")
	}
}

func TestLogAndMemorySenders(t *testing.T) {
	var buf strings.Builder
	l := Log{Logger: slog.New(slog.NewTextHandler(&buf, nil))}
	if err := l.Send(t.Context(), Message{To: "a@b.test", Subject: "Hi", Body: "link"}); err != nil || !strings.Contains(buf.String(), "a@b.test") {
		t.Errorf("log sender: %v %q", err, buf.String())
	}
	var m Memory
	_ = m.Send(t.Context(), Message{To: "x@y.test"})
	_ = m.Send(t.Context(), Message{To: "z@y.test"})
	if got := m.Sent(); len(got) != 2 || got[1].To != "z@y.test" {
		t.Errorf("memory sender: %+v", got)
	}
}

func TestSMTPGivesUpWhenTheContextEnds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close() // accepts nothing useful: the greeting never comes
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err = SMTP{Addr: ln.Addr().String(), From: "tower@example.test"}.Send(ctx, Message{To: "a@b.test", Subject: "s", Body: "b"})
	if err == nil {
		t.Error("a stalled server did not fail the send")
	}
}
