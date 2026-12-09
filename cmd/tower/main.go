// Command tower runs AI Budget Control Tower.
//
//	tower serve [-migrate]      run the server
//	tower migrate               apply database migrations and exit
//	tower seed [flags]          load the simulated company into the database
//	tower simulate [flags]      send simulated Claude Code telemetry for that company to the receiver
//	tower audit-verify -org X   check an organization's audit chain
//	tower version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/sungwoonpk/ai-budget-control-tower/internal/audit"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/auth"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/config"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/db"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/ingest"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/mail"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/org"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/receiver"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/server"
	"github.com/sungwoonpk/ai-budget-control-tower/internal/sim"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	var err error
	switch args[0] {
	case "serve":
		err = serve(ctx, args[1:], getenv, stderr)
	case "migrate":
		err = migrate(ctx, getenv, stdout)
	case "seed":
		err = seed(ctx, args[1:], getenv, stdout)
	case "simulate":
		err = simulate(ctx, args[1:], getenv, stdout)
	case "audit-verify":
		err = auditVerify(ctx, args[1:], getenv, stdout)
	case "version":
		fmt.Fprintln(stdout, version)
	case "help", "-h", "--help":
		usage(stdout)
	default:
		fmt.Fprintf(stderr, "tower: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}
	if err != nil {
		fmt.Fprintf(stderr, "tower %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprint(w, `usage: tower <command>

  serve [-migrate]        run the server (settings come from TOWER_* variables, see docs/running.md)
  migrate                 apply database migrations and exit
  seed [flags]            load the simulated company (tower seed -h for flags)
  simulate [flags]        send simulated telemetry to the receiver (tower simulate -h for flags)
  audit-verify -org SLUG  check an organization's audit chain
  version                 print the version
`)
}

func openDB(ctx context.Context, getenv func(string) string) (*db.DB, error) {
	url := getenv("TOWER_DATABASE_URL")
	if url == "" {
		return nil, errors.New("TOWER_DATABASE_URL is required")
	}
	return db.Open(ctx, url)
}

func migrate(ctx context.Context, getenv func(string) string, stdout io.Writer) error {
	d, err := openDB(ctx, getenv)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "migrations are up to date")
	return nil
}

func seed(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	cfg := sim.DefaultConfig()
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Uint64Var(&cfg.Seed, "seed", cfg.Seed, "random seed; the same seed gives the same company")
	fs.IntVar(&cfg.People, "people", cfg.People, "number of people")
	fs.StringVar(&cfg.Slug, "slug", cfg.Slug, "organization slug")
	fs.StringVar(&cfg.Name, "name", cfg.Name, "organization name")
	fs.StringVar(&cfg.Domain, "domain", cfg.Domain, "email domain of the simulated people")
	ifMissing := fs.Bool("if-missing", false, "do nothing when the organization already exists")
	asOf := fs.String("as-of", cfg.AsOf.Format("2006-01-02"), "the company's today, as YYYY-MM-DD")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w (flags: -seed -people -slug -name -domain -as-of -if-missing)", err)
	}
	day, err := time.Parse("2006-01-02", *asOf)
	if err != nil {
		return fmt.Errorf("-as-of must look like 2026-12-09: %w", err)
	}
	cfg.AsOf = day
	company, err := sim.Generate(cfg)
	if err != nil {
		return err
	}
	d, err := openDB(ctx, getenv)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		return err
	}
	if *ifMissing {
		if existing, err := org.OrganizationBySlug(ctx, d, cfg.Slug); err == nil {
			fmt.Fprintf(stdout, "%s (%s) already exists; nothing to do\n", existing.Name, existing.Slug)
			return nil
		} else if !errors.Is(err, org.ErrNotFound) {
			return err
		}
	}
	o, err := sim.Load(ctx, d, company)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "created %s (%s): %d units, %d people, %d seats\n", o.Name, o.Slug, len(company.Units), len(company.People), len(company.Seats))
	for _, p := range company.People {
		for _, r := range p.Roles {
			if r.ScopeKey == "" {
				fmt.Fprintf(stdout, "  %-8s %s (%s)\n", r.Role, p.Email, p.Name)
			}
		}
	}
	return nil
}

func auditVerify(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	fs := flag.NewFlagSet("audit-verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	slug := fs.String("org", "", "organization slug")
	if err := fs.Parse(args); err != nil || *slug == "" {
		return errors.New("usage: tower audit-verify -org SLUG")
	}
	d, err := openDB(ctx, getenv)
	if err != nil {
		return err
	}
	defer d.Close()
	o, err := org.OrganizationBySlug(ctx, d, *slug)
	if err != nil {
		return fmt.Errorf("organization %q: %w", *slug, err)
	}
	var bad *int64
	var n int
	err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		if bad, err = audit.Verify(ctx, tx, o.ID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, "SELECT count(*) FROM audit_log").Scan(&n)
	})
	if err != nil {
		return err
	}
	if bad != nil {
		return fmt.Errorf("the audit chain of %s is broken at entry %d", o.Slug, *bad)
	}
	fmt.Fprintf(stdout, "the audit chain of %s is intact (%d entries)\n", o.Slug, n)
	return nil
}

func serve(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	runMigrations := fs.Bool("migrate", false, "apply migrations before serving")
	if err := fs.Parse(args); err != nil {
		return errors.New("usage: tower serve [-migrate]")
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(stderr, nil))
	d, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer d.Close()
	if *runMigrations {
		if err := d.Migrate(ctx); err != nil {
			return err
		}
	}

	var sender mail.Sender
	switch {
	case cfg.DevLogMail:
		logger.Warn("sign-in emails are written to the log; use this only on a developer machine")
		sender = mail.Log{Logger: logger}
	default:
		sender = mail.SMTP{Addr: cfg.SMTPAddr, From: cfg.MailFrom, Name: "AI Budget Control Tower"}
	}

	var oidc *auth.OIDC
	if cfg.OIDCEnabled() {
		oidc, err = discoverOIDC(ctx, cfg, logger)
		if err != nil {
			return err
		}
	}

	srv, err := server.New(server.Options{DB: d, Auth: auth.NewService(d), OIDC: oidc, Mail: sender, Logger: logger,
		BaseURL: cfg.BaseURL, DefaultOrg: cfg.DefaultOrg})
	if err != nil {
		return err
	}
	httpServer := &http.Server{Addr: cfg.Addr, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}

	errc := make(chan error, 2)
	go func() { errc <- httpServer.ListenAndServe() }()
	logger.Info("listening", "addr", cfg.Addr, "base_url", cfg.BaseURL, "version", version, "sso", oidc != nil)

	// Telemetry: the receiver stores what agents send, the processor turns it into usage.
	var otlpServer *http.Server
	if cfg.OTLPEnabled() {
		otlpServer = &http.Server{Addr: cfg.OTLPAddr, Handler: receiver.New(receiver.Options{DB: d, Logger: logger,
			Window: ingest.Window{MaxAge: cfg.IngestMaxAge, MaxAhead: ingest.DefaultWindow.MaxAhead}}).Handler(),
			ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 60 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
		go func() { errc <- otlpServer.ListenAndServe() }()
		logger.Info("receiving telemetry (OTLP/HTTP)", "addr", cfg.OTLPAddr)
	}
	procCtx, stopProcessor := context.WithCancel(ctx)
	defer stopProcessor()
	processorDone := make(chan struct{})
	go func() {
		defer close(processorDone)
		(&ingest.Processor{DB: d, Log: logger}).Run(procCtx, 2*time.Second)
	}()

	select {
	case err := <-errc:
		stopProcessor()
		<-processorDone
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = httpServer.Shutdown(shutdownCtx)
	if otlpServer != nil {
		err = errors.Join(err, otlpServer.Shutdown(shutdownCtx))
	}
	srv.Wait()
	stopProcessor()
	<-processorDone
	return err
}

// discoverOIDC waits for the identity provider, which in the local stack can take a minute to start.
func discoverOIDC(ctx context.Context, cfg config.Config, logger *slog.Logger) (*auth.OIDC, error) {
	var lastErr error
	for attempt := 1; attempt <= 30; attempt++ {
		o, err := auth.NewOIDC(ctx, auth.OIDCConfig{Issuer: cfg.OIDCIssuer, DiscoveryURL: cfg.OIDCDiscoveryURL, ClientID: cfg.OIDCClientID,
			ClientSecret: cfg.OIDCClientSecret, RedirectURL: cfg.BaseURL + "/auth/oidc/callback", Secret: []byte(cfg.Secret)}, nil)
		if err == nil {
			return o, nil
		}
		lastErr = err
		logger.Warn("identity provider not ready", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, lastErr
}

func simulate(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	ucfg := sim.DefaultUsageConfig(time.Now().UTC().Truncate(24 * time.Hour))
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	slug := fs.String("org", "", "organization slug (required)")
	endpoint := fs.String("endpoint", "http://localhost:4318", "the receiver's address")
	token := fs.String("token", "", "a source token; without one a source named \"simulator\" is created")
	fs.IntVar(&ucfg.Days, "days", ucfg.Days, "days of history, ending yesterday; the receiver takes 35 unless TOWER_INGEST_MAX_AGE is raised")
	fs.Uint64Var(&ucfg.Seed, "seed", ucfg.Seed, "random seed")
	fs.Float64Var(&ucfg.Scale, "scale", ucfg.Scale, "multiplier on requests per active day")
	fs.Float64Var(&ucfg.Adoption, "adoption", ucfg.Adoption, "share of people who use Claude Code")
	fs.Float64Var(&ucfg.PersonalShare, "personal", ucfg.PersonalShare, "share of users whose telemetry carries a personal address")
	if err := fs.Parse(args); err != nil || *slug == "" || ucfg.Days < 1 {
		return errors.New("usage: tower simulate -org SLUG [-endpoint URL] [-token T] [-days N] [-seed N] [-scale X] [-adoption X] [-personal X]")
	}
	d, err := openDB(ctx, getenv)
	if err != nil {
		return err
	}
	defer d.Close()
	o, err := org.OrganizationBySlug(ctx, d, *slug)
	if err != nil {
		return fmt.Errorf("organization %q: %w", *slug, err)
	}
	var people []sim.UsagePerson
	err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text, email, name, COALESCE(started_on, DATE '2020-01-01'), ended_on FROM members ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p sim.UsagePerson
			if err := rows.Scan(&p.Key, &p.Email, &p.Name, &p.StartedOn, &p.EndedOn); err != nil {
				return err
			}
			people = append(people, p)
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	if len(people) == 0 {
		return fmt.Errorf("%s has no members; run tower seed first", o.Slug)
	}
	if *token == "" {
		op := org.Op{OrgID: o.ID, Actor: audit.System("simulator")}
		err = d.InOrg(ctx, o.ID, func(tx pgx.Tx) error {
			if err := org.EnableTool(ctx, tx, op, "claude_code"); err != nil {
				return err
			}
			_, *token, err = ingest.CreateSource(ctx, tx, op, "claude_code", "simulator "+time.Now().UTC().Format("2006-01-02 15:04"))
			return err
		})
		if err != nil {
			return err
		}
		fmt.Fprintln(stdout, "created a source for this run; revoke it from the sources page when you are done")
	}
	sender := &sim.Sender{Endpoint: *endpoint, Token: *token, Client: &http.Client{Timeout: 60 * time.Second}}
	sum, err := sim.GenerateUsage(people, ucfg, func(e sim.Export) error { return sender.Send(ctx, e) })
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "sent %d requests and %d errors from %d people (%d with a personal address) in %d exports, %s to %s\n",
		sum.Requests, sum.Errors, sum.Users, sum.PersonalAddresses, sum.Exports, sum.From.Format("2006-01-02"), sum.To.AddDate(0, 0, -1).Format("2006-01-02"))
	if sender.Rejected > 0 {
		fmt.Fprintf(stdout, "the receiver refused %d records: %s\n", sender.Rejected, strings.Join(sender.Messages, "; "))
	}
	return nil
}
