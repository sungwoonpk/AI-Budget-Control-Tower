package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/testdb"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/testidp"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// startServer runs `tower serve` in the background and returns its base URL and a stop function that waits for it.
func startServer(t *testing.T, env map[string]string) (base string, stop func() (int, string)) {
	t.Helper()
	d := testdb.New(t)
	addr := freeAddr(t)
	base = "http://" + addr
	all := map[string]string{
		"TOWER_DATABASE_URL": d.Pool().Config().ConnString(), "TOWER_ADDR": addr, "TOWER_BASE_URL": base,
		"TOWER_SECRET": strings.Repeat("s", 40), "TOWER_DEV_LOG_MAIL": "1",
	}
	for k, v := range env {
		all[k] = v
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	var mu sync.Mutex
	done := make(chan int, 1)
	go func() {
		code := run(ctx, []string{"serve", "-migrate"}, func(k string) string { return all[k] }, io.Discard, &syncWriter{&mu, &out})
		done <- code
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("the server never came up: %v\n%s", err, out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	return base, func() (int, string) {
		cancel()
		select {
		case code := <-done:
			mu.Lock()
			defer mu.Unlock()
			return code, out.String()
		case <-time.After(20 * time.Second):
			t.Fatal("the server did not shut down")
			return 0, ""
		}
	}
}

type syncWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestServeRunsAndStopsCleanly(t *testing.T) {
	base, stop := startServer(t, nil)
	if code, body := get(t, base+"/readyz"); code != 200 || !strings.Contains(body, "ready") {
		t.Errorf("readyz: %d %s", code, body)
	}
	if code, body := get(t, base+"/signin"); code != 200 || strings.Contains(body, "single sign-on") {
		t.Errorf("signin: %d", code)
	}
	code, logs := stop()
	if code != 0 {
		t.Errorf("exit code %d\n%s", code, logs)
	}
	for _, want := range []string{"listening", "shutting down", "written to the log"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log lacks %q:\n%s", want, logs)
		}
	}
}

func TestServeWithSingleSignOn(t *testing.T) {
	idp := testidp.New(t)
	base, stop := startServer(t, map[string]string{
		"TOWER_OIDC_ISSUER": idp.URL(), "TOWER_OIDC_CLIENT_ID": testidp.ClientID, "TOWER_OIDC_CLIENT_SECRET": testidp.ClientSecret,
	})
	if code, body := get(t, base+"/signin"); code != 200 || !strings.Contains(body, "single sign-on") {
		t.Errorf("signin: %d %s", code, body)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Get(base + "/auth/oidc/start")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if loc := resp.Header.Get("Location"); resp.StatusCode != 302 || !strings.HasPrefix(loc, idp.URL()+"/authorize") ||
		!strings.Contains(loc, "redirect_uri="+neturl.QueryEscape(base+"/auth/oidc/callback")) {
		t.Errorf("start: %d %s", resp.StatusCode, loc)
	}
	if code, logs := stop(); code != 0 || !strings.Contains(logs, "sso=true") {
		t.Errorf("exit %d\n%s", code, logs)
	}
}

func TestServeRefusesToStartWithABrokenConfig(t *testing.T) {
	d := testdb.New(t)
	url := d.Pool().Config().ConnString()
	var out, errOut bytes.Buffer
	env := map[string]string{"TOWER_DATABASE_URL": url, "TOWER_BASE_URL": "http://localhost:1", "TOWER_SECRET": "short"}
	code := run(context.Background(), []string{"serve"}, func(k string) string { return env[k] }, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "TOWER_SECRET") || !strings.Contains(errOut.String(), "TOWER_SMTP_ADDR") {
		t.Errorf("exit %d: %s", code, errOut.String())
	}
	if code := run(context.Background(), []string{"serve", "-nope"}, func(string) string { return "" }, &out, &errOut); code != 1 {
		t.Errorf("a bad flag: %d", code)
	}
	fmt.Fprint(io.Discard, out.String())
}
