// Package api serves the HTTP interface: the REST API and the embedded SPA.
package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/jobs"
	"github.com/MysticRyuujin/upkeepd/internal/mail"
	"github.com/MysticRyuujin/upkeepd/internal/service"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/web"
)

// Deps are the services the handlers need.
type Deps struct {
	Config     *config.Config
	DB         *store.Pool
	Log        *slog.Logger
	Clock      domain.Clock
	Accounts   *service.Accounts
	Households *service.Households
	Tasks      *service.Tasks
	Links      *service.Links
	Feeds      *service.Feeds
	Google     *service.Google
	CalDAV     *service.CalDAV
	Sync       *jobs.Sync
	Queue      *jobs.Queue
	// AttachmentJobs enqueues file removal in the transaction that deletes an
	// asset, so a cascade never leaves bytes with no row.
	AttachmentJobs *jobs.Attachments

	Assets      *service.Assets
	Profiles    *service.Profiles
	Settings    *service.Settings
	Attachments *service.Attachments
	Admin       *service.Admin
	Enrollment  *service.Enrollment
	SSO         *service.SSO
	Passkeys    *service.Passkeys
	Transfer    *service.Transfer
	Mailer      *mail.Sender
}

// Server holds the dependencies every handler shares.
type Server struct {
	cfg        *config.Config
	db         *store.Pool
	log        *slog.Logger
	clock      domain.Clock
	accounts   *service.Accounts
	households *service.Households
	tasks      *service.Tasks
	links      *service.Links
	feeds      *service.Feeds
	google     *service.Google
	caldav     *service.CalDAV
	sync       *jobs.Sync
	queue      *jobs.Queue

	assets         *service.Assets
	attachmentJobs *jobs.Attachments
	profiles       *service.Profiles
	settings       *service.Settings
	attachments    *service.Attachments
	admin          *service.Admin
	enrollment     *service.Enrollment
	sso            *service.SSO
	passkeys       *service.Passkeys
	transfer       *service.Transfer
	mailer         *mail.Sender

	router chi.Router

	// checkSchema is injected so tests can exercise readiness without a
	// migration provider.
	checkSchema func(context.Context) error
}

// New builds the HTTP server and its routes.
func New(d Deps) (*Server, error) {
	clock := d.Clock
	if clock == nil {
		clock = domain.SystemClock()
	}

	s := &Server{
		cfg:        d.Config,
		db:         d.DB,
		log:        d.Log,
		clock:      clock,
		accounts:   d.Accounts,
		households: d.Households,
		tasks:      d.Tasks,
		links:      d.Links,
		feeds:      d.Feeds,
		google:     d.Google,
		caldav:     d.CalDAV,
		sync:       d.Sync,
		queue:      d.Queue,

		assets:         d.Assets,
		attachmentJobs: d.AttachmentJobs,
		profiles:       d.Profiles,
		settings:       d.Settings,
		attachments:    d.Attachments,
		admin:          d.Admin,
		enrollment:     d.Enrollment,
		sso:            d.SSO,
		passkeys:       d.Passkeys,
		transfer:       d.Transfer,
		mailer:         d.Mailer,
		checkSchema: func(ctx context.Context) error {
			return store.CheckSchema(ctx, d.DB)
		},
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(RealIP(d.Config.TrustedProxies))
	r.Use(middleware.Recoverer)
	r.Use(SecurityHeaders)
	r.Use(RequestLogger(d.Log))

	spa, err := web.Handler(d.Config.MountPath())
	if err != nil {
		return nil, err
	}

	// A deadline on the root router would cut a large transfer at 30 seconds.
	// So every group below carries this one, except the four routes that move
	// a file. Those carry transferDeadline after the session check, so a
	// caller who is not signed in cannot hold a connection for the long bound.
	timeout := middleware.Timeout(30 * time.Second)
	signedIn := chi.Middlewares{s.requireSession, s.requireCSRF, s.requirePasswordChange}

	var documentationErr error
	mount := func(r chi.Router) {
		r.Group(func(r chi.Router) {
			r.Use(timeout)

			documentationErr = documentationRoutes(r, d.Config.MountPath())
			// Health endpoints sit outside /api so a proxy can probe them without
			// an API version in the path.
			r.Get("/healthz", s.handleLive)
			r.Get("/readyz", s.handleReady)

			// Completion links. GET renders a confirmation and changes nothing, so
			// a prefetcher, a mail gateway, or an antivirus scanner following the
			// URL cannot complete a chore. Only the POST acts.
			r.Get("/d/{token}", s.handleCompletionPage)
			r.Head("/d/{token}", s.handleCompletionPage)
			r.Post("/d/{token}", s.handleCompletionSubmit)

			// Published calendar feeds. The URL is the credential, so there is no
			// session here; the token names the household.
			r.Get("/feed/{token}", s.handleFeed)
			r.Head("/feed/{token}", s.handleFeed)

			r.Handle("/*", spa)
		})

		r.Route("/api/v1", func(r chi.Router) {
			r.NotFound(handleAPINotFound)
			r.MethodNotAllowed(handleAPIMethodNotAllowed)

			r.Group(func(r chi.Router) {
				r.Use(timeout)

				r.Get("/version", s.handleVersion)

				// Google posts here. It authenticates with the channel token it
				// was given, not with a session, and carries no change data: a
				// notification only says that something moved.
				r.Post("/webhooks/google", s.handleGoogleWebhook)

				// Google sends the browser back here after consent.
				r.Get("/oauth/google/callback", s.handleGoogleCallback)

				// Unauthenticated, but still origin-checked: these are state
				// changes a cross-site page must not be able to make.
				// What this instance offers, so the sign-in screen shows only the
				// options that actually work.
				r.Get("/auth/options", s.handleAuthOptions)

				// The token in the URL is the credential here, which is what lets
				// an invited person see what they are joining before signing in.
				r.Get("/invites/preview", s.handlePreviewInvite)

				// Single sign-on. The browser leaves and comes back, so these are
				// redirects rather than JSON, and the state parameter carries the
				// cross-site protection that an Origin header cannot.
				r.Get("/auth/sso/start", s.handleSSOStart)
				r.Get("/auth/sso/callback", s.handleSSOCallback)

				r.Group(func(r chi.Router) {
					r.Use(s.requireCSRF)
					r.Post("/auth/register", s.handleRegister)
					r.Post("/auth/login", s.handleLogin)
					r.Post("/auth/logout", s.handleLogout)

					// Signing in with a passkey and no password. The credential
					// says which account it belongs to, so these name nobody and
					// cannot be used to ask whether an address has an account.
					r.Post("/auth/passkey/login/begin", s.handleBeginPasskeyLogin)
					r.Post("/auth/passkey/login/finish", s.handleFinishPasskeyLogin)

					// Unauthenticated by necessity: whoever needs these cannot
					// sign in. Both are single-use and expiring.
					r.Post("/auth/password/forgot", s.handleRequestPasswordReset)
					r.Post("/auth/password/reset", s.handleResetPassword)
				})

				// Reachable before the second factor is cleared, because clearing
				// it is what these endpoints do.
				r.Group(func(r chi.Router) {
					r.Use(s.requirePartialSession, s.requireCSRF)
					r.Get("/auth/2fa/options", s.handleSecondFactorOptions)
					r.Post("/auth/2fa/verify", s.handleVerifySecondFactor)

					// A security key instead of a typed code. Same gate as the
					// code: the password is behind it, this is the second factor.
					r.Post("/auth/2fa/passkey/begin", s.handleBeginSecondFactorPasskey)
					r.Post("/auth/2fa/passkey/finish", s.handleFinishSecondFactorPasskey)

					// A code by email, checked by the same verify endpoint as the
					// app code it stands in for.
					r.Post("/auth/2fa/email", s.handleSendSecondFactorEmail)
				})

				// Reachable while a password change is outstanding, and nothing
				// else is. A separate group rather than an exception list inside
				// the gate: a route that must stay open says so at its
				// registration, and a new route cannot join this set by accident.
				r.Group(func(r chi.Router) {
					r.Use(s.requireSession, s.requireCSRF)

					// The interface has to be able to see the obligation.
					r.Get("/me", s.handleMe)

					// A credential change, so the same scope the other credential
					// routes need: a read or write token must not be able to take
					// the account it was minted from.
					r.Post("/auth/password/change", s.adminScope(s.handleChangePassword))
				})

				r.Group(func(r chi.Router) {
					r.Use(signedIn...)

					// Your own account: name, address, picture. Distinct from the
					// admin routes, which are about other people's.
					r.Patch("/me", s.adminScope(s.handleUpdateProfile))
					r.Put("/me/avatar", s.handleSetAvatar)
					r.Delete("/me/avatar", s.handleDeleteAvatar)
					r.Get("/users/{userID}/avatar", s.handleGetAvatar)
					r.Get("/auth/2fa", s.adminScope(s.handleTOTPStatus))
					r.Patch("/auth/2fa", s.adminScope(s.handleUpdateTOTPSettings))
					r.Post("/auth/2fa/begin", s.adminScope(s.handleBeginTOTP))
					r.Post("/auth/2fa/confirm", s.adminScope(s.handleConfirmTOTP))
					r.Post("/auth/2fa/recovery-codes", s.adminScope(s.handleRegenerateRecoveryCodes))
					r.Delete("/auth/2fa", s.adminScope(s.handleDisableTOTP))

					r.Get("/me/passkeys", s.adminScope(s.handleListPasskeys))
					r.Post("/me/passkeys/begin", s.adminScope(s.handleBeginPasskeyRegistration))
					r.Post("/me/passkeys/finish", s.adminScope(s.handleFinishPasskeyRegistration))
					r.Patch("/me/passkeys/{passkeyID}", s.adminScope(s.handleRenamePasskey))
					r.Delete("/me/passkeys/{passkeyID}", s.adminScope(s.handleDeletePasskey))

					r.Get("/templates", s.handleListTemplates)

					r.Post("/auth/email/send-verification", s.adminScope(s.handleSendVerification))
					r.Post("/auth/email/verify", s.adminScope(s.handleVerifyEmail))
					r.Post("/invites/accept", s.adminScope(s.handleAcceptInvite))

					r.Get("/attachments/limits", s.handleAttachmentLimits)

					// One agenda across every household. A household is a sharing
					// boundary, not a place, so switching tenant was never the way
					// to see a different building: locations are assets, and this
					// carries the one each entry sits under.
					r.Get("/agenda", s.handleGlobalAgenda)

					// Instance administration. A different thing from a household
					// role: an owner runs one household, an administrator runs the
					// server. The account routes reach no household data at all.
					r.Route("/admin", func(r chi.Router) {
						r.Use(s.requireScope(service.TokenScopeAdmin), s.requireAdmin)
						r.Get("/", s.handleAdminOverview)
						r.Get("/accounts", s.handleAdminListAccounts)
						r.Patch("/accounts/{userID}", s.handleAdminUpdateAccount)
						r.Delete("/accounts/{userID}", s.handleAdminDeleteAccount)
						r.Delete("/accounts/{userID}/2fa", s.handleAdminResetSecondFactor)
						r.Post("/mail/test", s.handleAdminTestMail)
						// SMTP and single sign-on, configurable here rather than
						// only in a file. The environment still wins where it is
						// set, and the screen shows that rather than pretending
						// an edit would apply.
						r.Put("/settings/access", s.handleAdminSaveAccess)
						// The relay and the provider decide where mail and
						// sign-ins go, so a token that leaks must not be able to
						// repoint them. A browser session only.
						r.Group(func(r chi.Router) {
							r.Use(s.requireBrowserAdmin)
							r.Put("/settings/smtp", s.handleAdminSaveSMTP)
							r.Delete("/settings/smtp", s.handleAdminClearSMTP)
							r.Put("/settings/sso", s.handleAdminSaveSSO)
							r.Delete("/settings/sso", s.handleAdminClearSSO)
						})

						// The household registry, and the record of what
						// administration did with it. Behind a stricter gate than
						// the account routes: these reach across every household or
						// hand out access to one, so an API token is refused even
						// when its owner is an administrator.
						//
						// Nothing here reads a task or an asset. Names, counts and
						// membership only. Seeing the contents needs the grant that
						// /open issues, which expires and which the household's own
						// audit log records.
						r.Group(func(r chi.Router) {
							r.Use(s.requireBrowserAdmin)
							r.Get("/households", s.handleAdminListHouseholds)
							r.Get("/audit", s.handleAdminAudit)
							r.Route("/households/{householdID}", func(r chi.Router) {
								r.Get("/", s.handleAdminGetHousehold)
								r.Delete("/", s.handleAdminDeleteHousehold)
								r.Get("/members", s.handleAdminListHouseholdMembers)
								r.Post("/members", s.handleAdminAddHouseholdMember)
								r.Patch("/members/{userID}", s.handleAdminSetHouseholdMemberRole)
								r.Delete("/members/{userID}", s.handleAdminRemoveHouseholdMember)
								r.Post("/open", s.handleAdminOpenHousehold)
								r.Delete("/open", s.handleAdminCloseHousehold)
							})
						})
					})

					r.Get("/tokens", s.adminScope(s.handleListAPITokens))
					r.Post("/tokens", s.adminScope(s.handleCreateAPIToken))
					r.Delete("/tokens/{tokenID}", s.adminScope(s.handleRevokeAPIToken))

					// The guide is documentation, a boolean, and the redirect URI
					// to paste into Google. A household admin reads it to find out
					// whether Connect is worth offering, so it stays open to them.
					r.Get("/integrations/google", s.adminScope(s.handleGoogleGuide))
					// Writing the credentials is not. They are instance-wide, like
					// the mail relay and single sign-on, and both of those sit
					// behind requireAdmin. This did not: any signed-in member of
					// any household could replace the OAuth client the whole
					// instance uses, point it at one they controlled, and collect
					// the next household's calendar authorisation.
					r.With(s.requireAdmin).Put("/integrations/google",
						s.adminScope(s.handleConfigureGoogle))

					r.Post("/households", s.handleCreateHousehold)
				})
			})

			r.With(signedIn...).With(transferDeadline).Post("/households/import", s.handleImportHousehold)

			r.Route("/households/{householdID}", func(r chi.Router) {
				r.Group(func(r chi.Router) {
					r.Use(timeout)
					r.Use(signedIn...)

					r.Get("/", s.handleGetHousehold)
					r.Patch("/", s.handleUpdateHousehold)

					// Owner only, and refused while anyone else is still a
					// member. Everything in the household cascades, so the
					// impact endpoint exists to say what that means before
					// the name is typed.
					r.Get("/delete-impact", s.handleHouseholdDeleteImpact)
					r.Delete("/", s.handleDeleteHousehold)
					r.Get("/members", s.adminScope(s.handleListMembers))
					r.Patch("/members/{userID}", s.adminScope(s.handleSetMemberRole))
					r.Delete("/members/{userID}", s.adminScope(s.handleRemoveMember))

					// The household's own record. It is how a member finds out
					// that an instance administrator opened the household, and
					// what they said they were doing.
					r.Get("/audit", s.handleHouseholdAudit)

					// Shared definitions. Reading is a member's right;
					// writing changes what every other member sees, so the
					// handlers require admin.
					r.Get("/task-categories", s.handleListTaskCategories)
					r.Post("/task-categories", s.handleCreateTaskCategory)
					r.Get("/task-categories/{taskCategoryID}/use", s.handleTaskCategoryUse)
					r.Put("/task-categories/{taskCategoryID}", s.handleUpdateTaskCategory)
					r.Delete("/task-categories/{taskCategoryID}", s.handleDeleteTaskCategory)

					r.Get("/invites", s.adminScope(s.handleListInvites))
					r.Post("/invites", s.adminScope(s.handleCreateInvite))
					r.Delete("/invites/{inviteID}", s.adminScope(s.handleRevokeInvite))

					r.Get("/assets", s.handleListAssets)
					r.Post("/assets", s.handleCreateAsset)
					r.Get("/assets/{assetID}", s.handleGetAsset)
					r.Put("/assets/{assetID}", s.handleUpdateAsset)
					r.Delete("/assets/{assetID}", s.handleDeleteAsset)

					r.Get("/asset-types", s.handleListAssetTypes)
					r.Post("/asset-types", s.handleCreateAssetType)
					r.Get("/asset-types/{assetTypeID}/catalog-update", s.handlePreviewAssetTypeCatalogUpdate)
					r.Put("/asset-types/{assetTypeID}/catalog-definition", s.handleApplyAssetTypeCatalogUpdate)
					r.Put("/asset-types/{assetTypeID}", s.handleUpdateAssetType)
					r.Delete("/asset-types/{assetTypeID}", s.handleDeleteAssetType)
					r.Get("/asset-type-catalog", s.handleListAssetTypeCatalog)
					r.Put("/asset-type-catalog/{catalogSlug}", s.handleInstallAssetTypeCatalogEntry)

					r.Get("/attachments", s.handleListAttachments)
					// A separate route rather than a content-type branch on
					// the upload: an upload is multipart and a link is
					// JSON, and one handler doing both reads as two anyway.
					r.Post("/attachment-links", s.handleAddAttachmentLink)
					r.Patch("/attachments/{attachmentID}", s.handleUpdateAttachment)
					r.Delete("/attachments/{attachmentID}", s.handleDeleteAttachment)

					r.Get("/meters", s.handleListMeters)
					r.Post("/meters", s.handleCreateMeter)
					r.Put("/meters/{meterID}", s.handleUpdateMeter)
					r.Delete("/meters/{meterID}", s.handleDeleteMeter)
					r.Get("/meters/{meterID}/readings", s.handleListMeterReadings)
					r.Post("/meters/{meterID}/readings", s.handleAddReading)

					r.Get("/tasks", s.handleListTasks)
					r.Post("/tasks", s.handleCreateTask)
					r.Get("/tasks/{taskID}", s.handleGetTask)
					r.Patch("/tasks/{taskID}", s.handleUpdateTask)
					r.Put("/tasks/{taskID}/schedule", s.handleReschedule)
					r.Delete("/tasks/{taskID}", s.handleDeleteTask)

					r.Get("/calendar-accounts", s.handleListCalendarAccounts)
					r.Post("/calendar-accounts/google", s.handleGoogleConnect)
					r.Post("/calendar-accounts/caldav", s.handleConnectCalDAV)
					r.Delete("/calendar-accounts/{accountID}", s.handleDisconnectCalendar)
					r.Patch("/calendar-accounts/{accountID}", s.handleSetCalendarSurfaces)
					r.Post("/calendar-accounts/{accountID}/sync", s.handleSyncNow)

					r.Post("/templates/apply", s.handleApplyTemplate)
					r.Post("/schedule/preview", s.handleSchedulePreview)

					r.Get("/feeds", s.handleListFeeds)
					r.Post("/feeds", s.handleCreateFeed)
					r.Delete("/feeds/{feedID}", s.handleRevokeFeed)

					r.Get("/agenda", s.handleAgenda)
					r.Post("/occurrences/{occurrenceID}/complete", s.handleComplete)
					r.Post("/occurrences/{occurrenceID}/skip", s.handleSkip)
					r.Post("/occurrences/{occurrenceID}/snooze", s.handleSnooze)
				})

				r.Group(func(r chi.Router) {
					r.Use(signedIn...)
					r.Use(transferDeadline)

					r.Post("/attachments", s.handleUploadAttachment)
					r.Get("/attachments/{attachmentID}", s.handleDownloadAttachment)
					r.Get("/export", s.handleExportHousehold)
				})
			})
		})
	}

	if prefix := d.Config.MountPath(); prefix != "" {
		r.Route(prefix, mount)
	} else {
		mount(r)
	}

	s.router = r
	if documentationErr != nil {
		return nil, documentationErr
	}
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

// Version is set at build time with -ldflags.
var Version = "dev"

func (s *Server) handleVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"version": Version})
}

// HTTPServer wraps the router with timeouts that bound a slow or hostile
// client. Go's defaults are unlimited, which lets a handful of idle
// connections hold resources indefinitely. transferDeadline extends the read
// and write timeouts for the routes that move a file.
func (s *Server) HTTPServer() *http.Server {
	return &http.Server{
		Addr:              s.cfg.ListenAddr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}
}
