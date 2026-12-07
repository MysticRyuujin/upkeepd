// Command upkeepd runs the Upkeepd server.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/MysticRyuujin/upkeepd/internal/api"
	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/jobs"
	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/mcpbridge"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
)

const shutdownTimeout = 20 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "upkeepd: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "", "serve":
		return serve()
	case "migrate":
		return migrate()
	case "version":
		fmt.Println(api.Version)
		return nil
	case "mcp":
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return mcpbridge.Run(ctx, api.Version)
	case "healthcheck":
		return healthcheck()
	default:
		return fmt.Errorf("unknown command %q, want serve, migrate, version, healthcheck, or mcp", cmd)
	}
}

// healthcheck probes the running server from inside its own container.
//
// The image is distroless, so there is no curl or shell for a Compose or
// Kubernetes probe to call. Without this the only thing a healthcheck can run
// is the binary itself, which proves the file is executable and nothing more.
//
// Liveness, not readiness: a database that is briefly away should not have the
// orchestrator kill a server that is answering. Probe /readyz for that.
func healthcheck() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	host, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", cfg.ListenAddr, err)
	}
	// A wildcard bind is not an address to dial.
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	target := "http://" + net.JoinHostPort(host, port) + cfg.MountPath() + "/healthz"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned %s", target, resp.Status)
	}
	return nil
}

func setup() (*config.Config, *slog.Logger, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, err
	}
	return cfg, newLogger(cfg), nil
}

func newLogger(cfg *config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}

// migrate applies migrations and exits. Operators who would rather not have
// the server touch the schema run this as a separate step and set
// UPKEEPD_AUTO_MIGRATE=false.
func migrate() error {
	cfg, log, err := setup()
	if err != nil {
		return err
	}
	ctx := context.Background()

	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()

	return store.Migrate(ctx, db, log)
}

func serve() error {
	cfg, log, err := setup()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Load the instance secret before anything else touches credentials: a
	// data directory that is not writable must fail now, not at first use.
	instanceSecret, err := config.LoadOrCreateInstanceSecret(cfg.DataDir)
	if err != nil {
		return err
	}

	db, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()

	if cfg.AutoMigrate {
		if err := store.Migrate(ctx, db, log); err != nil {
			return err
		}
	} else if err := store.CheckSchema(ctx, db); err != nil {
		return fmt.Errorf("%w (run 'upkeepd migrate' or set UPKEEPD_AUTO_MIGRATE=true)", err)
	}

	// A misconfigured role silently disables tenant isolation, so warn at
	// startup as well as failing readiness. An operator reading logs should
	// not have to poll /readyz to discover it.
	if err := db.CheckIsolation(ctx); err != nil {
		log.Error("tenant isolation is not active", "error", err)
	}

	clock := domain.SystemClock()
	accounts, err := service.NewAccounts(db, clock, instanceSecret, cfg.BaseURL.Host)
	if err != nil {
		return err
	}
	if accounts, err = accounts.WithConfiguredAdmin(cfg.Admin.Email); err != nil {
		return err
	}
	if err := announceBootstrapAdmin(ctx, accounts, cfg.Admin, log); err != nil {
		return err
	}

	admin, err := service.NewAdmin(db, clock).WithConfiguredAdmin(cfg.Admin.Email)
	if err != nil {
		return err
	}

	queue := jobs.NewQueue(db)
	tasks := service.NewTasks(db, clock)
	links := service.NewLinks(db, tasks, clock, instanceSecret)
	feeds := service.NewFeeds(db, links, clock, cfg.BaseURL.String())
	googleSvc, err := service.NewGoogle(db, links, clock, instanceSecret, cfg.BaseURL.String())
	if err != nil {
		return err
	}
	caldavSvc, err := service.NewCalDAV(
		db, links, clock, instanceSecret, cfg.BaseURL.String(), cfg.CalDAVAllowPrivate)
	if err != nil {
		return err
	}
	syncJobs := jobs.NewSync(db, queue, googleSvc, caldavSvc, clock, log)

	// SMTP and single sign-on are read through Settings, which prefers the
	// environment where it is set and otherwise reads what an administrator
	// saved. Reading per use rather than capturing here is what lets the admin
	// screen change either without a restart.
	settings, err := service.NewSettings(db, instanceSecret, cfg.SMTP, cfg.OIDC, cfg.AccessEnv)
	if err != nil {
		return err
	}
	mailer := mail.New(func() config.SMTP { return settings.SMTP(ctx) })

	switch effective := settings.SMTP(ctx); {
	case effective.Configured():
		log.Info("outbound mail enabled",
			"relay", effective.Addr(), "from", effective.From, "tls", effective.TLS,
			"source", sourceOf(settings.SMTPFromEnv()))
		if effective.InsecureSkipVerify {
			log.Warn("SMTP certificate verification is disabled",
				"setting", "UPKEEPD_SMTP_INSECURE_SKIP_VERIFY")
		}
	default:
		// Worth saying at every startup: without a relay, invites, password
		// resets, and address verification all refuse rather than fail quietly.
		log.Warn("no SMTP relay configured: invites, password resets, and email verification are unavailable",
			"hint", "set it in Admin, or with UPKEEPD_SMTP_HOST")
	}

	attachments, err := service.NewAttachments(db, cfg.AttachmentDir(), cfg.Attachments)
	if err != nil {
		return err
	}
	attachmentJobs := jobs.NewAttachments(db, queue, attachments, log)
	profiles, err := service.NewProfiles(db, cfg.AvatarDir())
	if err != nil {
		return err
	}
	if profiles, err = profiles.WithConfiguredAdmin(cfg.Admin.Email); err != nil {
		return err
	}
	enrollment, err := service.NewEnrollment(db, mailer, clock, cfg.BaseURL.String()).
		WithConfiguredAdmin(cfg.Admin.Email)
	if err != nil {
		return err
	}
	sso := service.NewSSO(
		func() config.OIDC { return settings.OIDC(ctx) },
		settings.Access,
		accounts, profiles, db, clock, cfg.URL("api", "v1", "auth", "sso", "callback"))
	// A provider changed in the admin screen must not keep using the old
	// discovery document.
	settings.OnChange(sso.Invalidate)
	if effective := settings.OIDC(ctx); effective.Configured() {
		log.Info("single sign-on enabled",
			"issuer", effective.Issuer, "redirect_uri", sso.RedirectURI(),
			"source", sourceOf(settings.OIDCFromEnv()))
	}

	// A relying party that cannot be built is not fatal: the browser refuses
	// WebAuthn outside a secure context anyway, so an instance served over
	// plain http simply does not offer passkeys, and says so in its
	// capabilities rather than failing to start.
	relyingParty, err := auth.NewWebAuthn(cfg.BaseURL, "Upkeepd")
	if err != nil {
		log.Warn("passkeys are unavailable", "reason", err)
		relyingParty = nil
	}
	passkeys := service.NewPasskeys(db, relyingParty, accounts, clock)

	srv, err := api.New(api.Deps{
		Config:     cfg,
		DB:         db,
		Log:        log,
		Clock:      clock,
		Accounts:   accounts,
		Households: service.NewHouseholds(db),
		Tasks:      tasks,
		Links:      links,
		Feeds:      feeds,
		Google:     googleSvc,
		CalDAV:     caldavSvc,
		Sync:       syncJobs,
		Queue:      queue,

		AttachmentJobs: attachmentJobs,
		Assets:         service.NewAssets(db),
		Profiles:       profiles,
		Settings:       settings,
		Attachments:    attachments,
		Admin:          admin,
		Enrollment:     enrollment,
		SSO:            sso,
		Passkeys:       passkeys,
		Transfer:       service.NewTransfer(db, tasks, attachments, clock, cfg.BaseURL.String()),
		Mailer:         mailer,
	})
	if err != nil {
		return err
	}
	httpSrv := srv.HTTPServer()

	// The worker runs in-process. A self-hosted deployment stays one container
	// and one database; there is no separate worker to forget to start.
	worker := jobs.NewWorker(queue, db.Raw(), jobs.DefaultConfig(), log)
	reminders := jobs.NewReminders(db, queue, clock, log, cfg.BaseURL.String())
	// A fixed schedule is materialized ahead and only re-run when it is
	// touched, so the tick tops up the ones nobody has completed lately.
	reminders.Projector = tasks
	reminders.Register(worker)
	syncJobs.Register(worker)
	attachmentJobs.Register(worker)

	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		if err := worker.Run(ctx); err != nil {
			log.Error("job worker stopped", "error", err)
		}
	}()
	// A minute is fine: reminders are for chores, and the tick is idempotent,
	// so an instance that was down simply catches up on its next pass.
	go reminders.Scheduler(ctx, time.Minute, 6*time.Hour)
	// Polling runs whether or not push is working: Google drops notifications
	// for a channel nobody is listening on, and a LAN-only instance cannot
	// receive them at all. Push only makes it quicker.
	go syncJobs.Scheduler(ctx, 5*time.Minute, 12*time.Hour)
	// The backstop for files whose removal job never ran, and for uploads that
	// died between writing the file and committing the row. Daily is often
	// enough: nothing depends on it for correctness.
	go attachmentJobs.Scheduler(ctx, 24*time.Hour)

	// The external URL is the one thing Upkeepd cannot infer, and every
	// absolute link is built from it: OAuth redirects, feed subscriptions,
	// completion links, and the invitation emails. Printing the derived URLs
	// at startup turns "what exactly do I paste into Google" into a log line
	// rather than a guess.
	log.Info("external URLs",
		"base", cfg.BaseURL.String(),
		"sso_callback", cfg.URL("api", "v1", "auth", "sso", "callback"),
		"google_callback", cfg.URL("api", "v1", "oauth", "google", "callback"),
		"feeds", cfg.URL("feed")+"/{token}",
	)
	if cfg.BaseURL.Scheme == "https" && len(cfg.TrustedProxies) == 0 {
		// Not fatal: every request simply appears to come from the proxy,
		// which is inconvenient rather than exploitable. Worth saying, since
		// it silently flattens rate limiting and the audit log.
		log.Warn("UPKEEPD_BASE_URL is https but no trusted proxies are set, so every request will appear to come from the proxy",
			"hint", "set UPKEEPD_TRUSTED_PROXIES to the network the proxy connects from")
	}

	errc := make(chan error, 1)
	go func() {
		log.Info("listening",
			"addr", cfg.ListenAddr,
			"base_url", cfg.BaseURL.String(),
			"version", api.Version,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	var listenErr error
	select {
	case listenErr = <-errc:
		// Nothing else cancels the context on this path, and the worker and
		// schedulers run until it is cancelled.
		stop()
	case <-ctx.Done():
		log.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err = httpSrv.Shutdown(shutdownCtx)
	if listenErr != nil {
		err = listenErr
	}
	// After the listener, so no request can start a reset behind this, and
	// before the pool closes under one.
	enrollment.Close()
	// A job still running writes its outcome through the pool, which the
	// deferred Close takes away. Wait for the worker, within the same budget.
	select {
	case <-workerDone:
	case <-shutdownCtx.Done():
		log.Warn("job worker did not stop before the shutdown timeout")
	}
	return err
}

// sourceOf names where a setting came from, so a surprising value is traceable
// to a file rather than to a screen, or the other way round.
func sourceOf(fromEnv bool) string {
	if fromEnv {
		return "environment"
	}
	return "admin screen"
}

// announceBootstrapAdmin makes sure somebody can administer this instance, and
// says so where an operator will see it.
//
// A generated password is written to the log in full. That is the point: it is
// the only copy, it is marked for replacement at first sign-in, and the
// alternative is an instance whose first visitor becomes its administrator.
func announceBootstrapAdmin(
	ctx context.Context, accounts *service.Accounts, cfg config.Admin, log *slog.Logger,
) error {
	result, err := accounts.EnsureBootstrapAdmin(ctx, cfg)
	if err != nil {
		return fmt.Errorf("bootstrap administrator: %w", err)
	}

	switch {
	case result.Created && result.Password != "":
		log.Warn("created an administrator account with a generated password",
			"email", result.Email,
			"password", result.Password,
			"action", "sign in and change it now; it is not shown again")
	case result.Created:
		log.Info("created the administrator account", "email", result.Email)
	case result.Promoted:
		log.Info("granted administrator to the configured account", "email", result.Email)
	}
	return nil
}
