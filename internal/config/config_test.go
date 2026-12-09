package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

var good = map[string]string{
	"TOWER_DATABASE_URL": "postgres://u:p@localhost/db",
	"TOWER_BASE_URL":     "http://localhost:8080/",
	"TOWER_SECRET":       strings.Repeat("s", 32),
	"TOWER_SMTP_ADDR":    "localhost:1025",
}

func with(over map[string]string) map[string]string {
	m := map[string]string{}
	for k, v := range good {
		m[k] = v
	}
	for k, v := range over {
		m[k] = v
	}
	return m
}

func TestLoadAcceptsAGoodConfig(t *testing.T) {
	c, err := Load(env(good))
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.BaseURL != "http://localhost:8080" || c.CookieSecure() || c.OIDCEnabled() {
		t.Errorf("unexpected: %+v", c)
	}
	if c.OTLPAddr != ":4318" || !c.OTLPEnabled() {
		t.Errorf("the receiver should listen on :4318 by default: %+v", c)
	}
	if c, err := Load(env(with(map[string]string{"TOWER_OTLP_ADDR": "off"}))); err != nil || c.OTLPEnabled() {
		t.Errorf("off: %+v %v", c, err)
	}
	if c.IngestMaxAge != 35*24*time.Hour {
		t.Errorf("the default window is 35 days: %v", c.IngestMaxAge)
	}
	if c, err := Load(env(with(map[string]string{"TOWER_INGEST_MAX_AGE": "2200h"}))); err != nil || c.IngestMaxAge != 2200*time.Hour {
		t.Errorf("a longer window: %v %v", c.IngestMaxAge, err)
	}
	for _, bad := range []string{"90", "soon", "30m", "-5h"} {
		if _, err := Load(env(with(map[string]string{"TOWER_INGEST_MAX_AGE": bad}))); err == nil || !strings.Contains(err.Error(), "TOWER_INGEST_MAX_AGE") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	c, err = Load(env(with(map[string]string{"TOWER_BASE_URL": "https://tower.example.test"})))
	if err != nil || !c.CookieSecure() {
		t.Errorf("https: %+v %v", c, err)
	}
}

func TestLoadRefusesBrokenConfigs(t *testing.T) {
	cases := map[string]map[string]string{
		"no database":                {"TOWER_DATABASE_URL": ""},
		"no base url":                {"TOWER_BASE_URL": ""},
		"base url with a path":       {"TOWER_BASE_URL": "http://localhost:8080/app"},
		"base url that is not http":  {"TOWER_BASE_URL": "ftp://localhost"},
		"short secret":               {"TOWER_SECRET": "short"},
		"no mail":                    {"TOWER_SMTP_ADDR": ""},
		"both mail modes":            {"TOWER_DEV_LOG_MAIL": "1"},
		"half an OIDC setup":         {"TOWER_OIDC_ISSUER": "http://idp.test"},
		"OIDC secret without issuer": {"TOWER_OIDC_CLIENT_SECRET": "x"},
	}
	for name, over := range cases {
		if _, err := Load(env(with(over))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A discovery URL is optional and does not by itself turn single sign-on on.
	if c, err := Load(env(with(map[string]string{"TOWER_OIDC_DISCOVERY_URL": "http://keycloak:8080/realms/tower"}))); err != nil || c.OIDCEnabled() {
		t.Errorf("discovery url alone: %+v %v", c, err)
	}
	// Dev log mail alone is fine.
	if _, err := Load(env(with(map[string]string{"TOWER_SMTP_ADDR": "", "TOWER_DEV_LOG_MAIL": "1"}))); err != nil {
		t.Errorf("dev log mail: %v", err)
	}
	// Every problem is reported at once.
	_, err := Load(env(map[string]string{}))
	if err == nil || !strings.Contains(err.Error(), "TOWER_DATABASE_URL") || !strings.Contains(err.Error(), "TOWER_SECRET") {
		t.Errorf("combined error: %v", err)
	}
}
