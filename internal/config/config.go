// Package config reads the server's settings from the environment and refuses combinations that cannot work.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Config is everything the server needs from outside.
type Config struct {
	Addr string
	// OTLPAddr is where the telemetry receiver listens (OTLP over HTTP, conventionally port 4318). "off" turns the
	// receiver off, for a deployment that runs it elsewhere or not at all.
	OTLPAddr string
	// IngestMaxAge is how old a record's timestamp may be when it arrives (TOWER_INGEST_MAX_AGE, a Go duration such as
	// 840h). Longer than the default only to load history, for example from the simulator.
	IngestMaxAge time.Duration
	DatabaseURL  string
	// BaseURL is how browsers reach the server, for example http://localhost:8080. Sign-in links and the OIDC
	// redirect are built from it, and the cookie is marked Secure when it is https.
	BaseURL string
	// Secret signs short-lived cookies. At least 32 characters; generate one with `openssl rand -base64 32`.
	Secret string
	// DefaultOrg is the organization slug used when a sign-in names none. Optional when there is only one.
	DefaultOrg string

	SMTPAddr string
	MailFrom string
	// DevLogMail writes sign-in emails to the log instead of sending them. A link in a log is a credential: this is
	// for a developer's own machine.
	DevLogMail bool

	OIDCIssuer string
	// OIDCDiscoveryURL is where the server fetches the provider's configuration when that is not the issuer's
	// address (a container network). Optional.
	OIDCDiscoveryURL string
	OIDCClientID     string
	OIDCClientSecret string
}

// Load reads TOWER_* variables through getenv (os.Getenv in the program, a map in tests).
func Load(getenv func(string) string) (Config, error) {
	c := Config{
		Addr:             orDefault(getenv("TOWER_ADDR"), ":8080"),
		OTLPAddr:         orDefault(getenv("TOWER_OTLP_ADDR"), ":4318"),
		DatabaseURL:      getenv("TOWER_DATABASE_URL"),
		BaseURL:          strings.TrimRight(getenv("TOWER_BASE_URL"), "/"),
		Secret:           getenv("TOWER_SECRET"),
		DefaultOrg:       getenv("TOWER_ORG"),
		SMTPAddr:         getenv("TOWER_SMTP_ADDR"),
		MailFrom:         orDefault(getenv("TOWER_MAIL_FROM"), "tower@localhost"),
		DevLogMail:       getenv("TOWER_DEV_LOG_MAIL") == "1",
		OIDCIssuer:       getenv("TOWER_OIDC_ISSUER"),
		OIDCDiscoveryURL: getenv("TOWER_OIDC_DISCOVERY_URL"),
		OIDCClientID:     getenv("TOWER_OIDC_CLIENT_ID"),
		OIDCClientSecret: getenv("TOWER_OIDC_CLIENT_SECRET"),
	}
	var errs []error
	c.IngestMaxAge = 35 * 24 * time.Hour
	if v := getenv("TOWER_INGEST_MAX_AGE"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Hour {
			errs = append(errs, errors.New("TOWER_INGEST_MAX_AGE must be a duration of at least an hour, such as 840h"))
		} else {
			c.IngestMaxAge = d
		}
	}
	if err := c.Validate(); err != nil {
		errs = append(errs, errors.Unwrap(err))
	}
	if len(errs) == 0 {
		return c, nil
	}
	return c, fmt.Errorf("configuration: %w", errors.Join(errs...))
}

// OTLPEnabled reports whether the telemetry receiver should run.
func (c Config) OTLPEnabled() bool { return c.OTLPAddr != "off" }

// OIDCEnabled reports whether single sign-on is configured.
func (c Config) OIDCEnabled() bool { return c.OIDCIssuer != "" }

// CookieSecure reports whether cookies should carry the Secure flag.
func (c Config) CookieSecure() bool { return strings.HasPrefix(c.BaseURL, "https://") }

// Validate checks that the settings fit together.
func (c Config) Validate() error {
	var errs []error
	if c.DatabaseURL == "" {
		errs = append(errs, errors.New("TOWER_DATABASE_URL is required"))
	}
	if u, err := url.Parse(c.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" {
		errs = append(errs, errors.New("TOWER_BASE_URL is required and must look like http://localhost:8080 (no path)"))
	}
	if len(c.Secret) < 32 {
		errs = append(errs, errors.New("TOWER_SECRET is required and must be at least 32 characters (openssl rand -base64 32)"))
	}
	if c.SMTPAddr == "" && !c.DevLogMail {
		errs = append(errs, errors.New("set TOWER_SMTP_ADDR to a mail server, or TOWER_DEV_LOG_MAIL=1 on a developer machine"))
	}
	if c.SMTPAddr != "" && c.DevLogMail {
		errs = append(errs, errors.New("TOWER_SMTP_ADDR and TOWER_DEV_LOG_MAIL=1 cannot both be set"))
	}
	if c.OIDCEnabled() != (c.OIDCClientID != "") || c.OIDCEnabled() != (c.OIDCClientSecret != "") {
		errs = append(errs, errors.New("TOWER_OIDC_ISSUER, TOWER_OIDC_CLIENT_ID and TOWER_OIDC_CLIENT_SECRET go together"))
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("configuration: %w", errors.Join(errs...))
}

func orDefault(v, d string) string {
	if v == "" {
		return d
	}
	return v
}
