package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/config"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// Settings holds the instance configuration an administrator can change
// without a redeploy.
//
// The calendar providers have been configurable from the admin screen since
// M6; SMTP and single sign-on being environment-only was an inconsistency, not
// a decision. Both now live here too.
//
// The environment still wins where it is set, so a compose file stays the
// source of truth for anyone who wants one, and a value set in a file cannot
// be silently overridden from a browser.
type Settings struct {
	db     *store.Pool
	cipher *auth.Cipher

	// envSMTP and envOIDC are what the process started with. A configured
	// field here is locked in the UI rather than merged, because a half-file
	// half-database configuration is the kind that nobody can debug.
	envSMTP config.SMTP
	envOIDC config.OIDC

	// envAccess is per field rather than all-or-nothing: the access policy
	// always has a value, so "is it configured" cannot be asked of the value
	// the way it is of a relay host.
	envAccess config.AccessEnv

	// Changing either at runtime has to reach the services already holding
	// them, so they subscribe rather than re-reading on every use.
	mu        sync.RWMutex
	observers []func()
}

// NewSettings builds the service. The cipher gets its own purpose, so a
// ciphertext cannot be moved between this and the calendar credential store.
func NewSettings(
	db *store.Pool, instanceSecret []byte,
	envSMTP config.SMTP, envOIDC config.OIDC, envAccess config.AccessEnv,
) (*Settings, error) {
	cipher, err := auth.NewCipher(instanceSecret, "instance-settings")
	if err != nil {
		return nil, err
	}
	return &Settings{
		db: db, cipher: cipher,
		envSMTP: envSMTP, envOIDC: envOIDC, envAccess: envAccess,
	}, nil
}

// OnChange registers a callback fired after a successful write, so a service
// holding the old configuration can pick up the new one.
func (s *Settings) OnChange(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observers = append(s.observers, fn)
}

func (s *Settings) notify() {
	s.mu.RLock()
	observers := append([]func(){}, s.observers...)
	s.mu.RUnlock()
	for _, fn := range observers {
		fn()
	}
}

// SMTPFromEnv reports whether the relay is pinned by the environment.
func (s *Settings) SMTPFromEnv() bool { return s.envSMTP.Configured() }

// OIDCFromEnv reports whether single sign-on is pinned by the environment.
func (s *Settings) OIDCFromEnv() bool { return s.envOIDC.Configured() }

type smtpConfig struct {
	Host               string `json:"host"`
	Port               int    `json:"port"`
	Username           string `json:"username"`
	From               string `json:"from"`
	FromName           string `json:"from_name"`
	TLS                string `json:"tls"`
	InsecureSkipVerify bool   `json:"insecure_skip_verify"`
}

// SMTP returns the effective relay configuration.
func (s *Settings) SMTP(ctx context.Context) config.SMTP {
	if s.envSMTP.Configured() {
		return s.envSMTP
	}

	var stored smtpConfig
	secret, ok := s.load(ctx, "smtp", &stored)
	if !ok || stored.Host == "" {
		return config.SMTP{}
	}
	return config.SMTP{
		Host:               stored.Host,
		Port:               stored.Port,
		Username:           stored.Username,
		Password:           secret,
		From:               stored.From,
		FromName:           stored.FromName,
		TLS:                stored.TLS,
		InsecureSkipVerify: stored.InsecureSkipVerify,
	}
}

// SMTPInput is what the admin screen submits.
type SMTPInput struct {
	Host     string
	Port     int
	Username string
	// Password empty leaves the stored one alone, so the host can be edited
	// without retyping a secret the UI never shows back.
	Password           string
	From               string
	FromName           string
	TLS                string
	InsecureSkipVerify bool
}

// SaveSMTP stores the relay configuration.
func (s *Settings) SaveSMTP(ctx context.Context, actor uuid.UUID, in SMTPInput) error {
	if s.envSMTP.Configured() {
		return badInput("SMTP is set by the environment on this instance, so it cannot be changed here")
	}

	in.Host = strings.TrimSpace(in.Host)
	if in.Host == "" {
		return badInput("enter the relay's hostname")
	}
	in.TLS = strings.ToLower(strings.TrimSpace(in.TLS))
	switch in.TLS {
	case config.TLSStartTLS, config.TLSImplicit, config.TLSNone:
	case "":
		in.TLS = config.TLSStartTLS
	default:
		return badInput("encryption must be starttls, implicit, or none")
	}
	if in.Port == 0 {
		in.Port = 587
		if in.TLS == config.TLSImplicit {
			in.Port = 465
		}
	}
	if in.Port < 1 || in.Port > 65535 {
		return badInput("port must be between 1 and 65535")
	}
	if _, err := mail.ParseAddress(strings.TrimSpace(in.From)); err != nil {
		return badInput("enter a valid from address")
	}
	if in.FromName == "" {
		in.FromName = "Upkeepd"
	}

	// A password on the wire in clear is refused here rather than at the
	// relay, where the failure is opaque.
	if in.Username != "" && in.TLS == config.TLSNone {
		return badInput("a username cannot be used without encryption")
	}
	in.Username = strings.TrimSpace(in.Username)
	// A relay with no username is sent no password, so none is stored.
	if in.Username == "" {
		in.Password = ""
	}

	return s.save(ctx, actor, "smtp", smtpConfig{
		Host:               in.Host,
		Port:               in.Port,
		Username:           in.Username,
		From:               strings.TrimSpace(in.From),
		FromName:           strings.TrimSpace(in.FromName),
		TLS:                in.TLS,
		InsecureSkipVerify: in.InsecureSkipVerify,
	}, in.Password, func(stored []byte, hasSecret bool) (bool, error) {
		if in.Username == "" {
			return false, nil
		}
		if !hasSecret {
			return false, badInput("enter the relay password")
		}
		var old smtpConfig
		if err := json.Unmarshal(stored, &old); err != nil {
			return false, err
		}
		// The stored password was given for one relay. Sent anywhere else,
		// or with less protection, it is disclosed to whoever is there.
		if !strings.EqualFold(old.Host, in.Host) || old.Port != in.Port || old.TLS != in.TLS ||
			(in.InsecureSkipVerify && !old.InsecureSkipVerify) {
			return false, badInput(
				"enter the relay password again: the stored one is not sent to a different host, port, or encryption setting")
		}
		return true, nil
	})
}

// ClearSMTP removes the stored relay, disabling every flow that needs mail.
func (s *Settings) ClearSMTP(ctx context.Context) error { return s.clear(ctx, "smtp") }

type oidcConfig struct {
	Issuer      string   `json:"issuer"`
	ClientID    string   `json:"client_id"`
	Label       string   `json:"label"`
	Scopes      []string `json:"scopes"`
	AllowSignup bool     `json:"allow_signup"`
}

// OIDC returns the effective single sign-on configuration.
func (s *Settings) OIDC(ctx context.Context) config.OIDC {
	if s.envOIDC.Configured() {
		return s.envOIDC
	}

	var stored oidcConfig
	secret, ok := s.load(ctx, "oidc", &stored)
	if !ok || stored.Issuer == "" || stored.ClientID == "" || secret == "" {
		return config.OIDC{}
	}
	scopes := stored.Scopes
	if len(scopes) == 0 {
		scopes = []string{"openid", "email", "profile"}
	}
	label := stored.Label
	if label == "" {
		label = "Sign in with SSO"
	}
	return config.OIDC{
		Issuer:       stored.Issuer,
		ClientID:     stored.ClientID,
		ClientSecret: secret,
		Label:        label,
		Scopes:       scopes,
		AllowSignup:  stored.AllowSignup,
	}
}

// OIDCInput is what the admin screen submits.
type OIDCInput struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	Label        string
	AllowSignup  bool
}

// SaveOIDC stores the single sign-on configuration.
func (s *Settings) SaveOIDC(ctx context.Context, actor uuid.UUID, in OIDCInput) error {
	if s.envOIDC.Configured() {
		return badInput("single sign-on is set by the environment on this instance, so it cannot be changed here")
	}

	in.Issuer = strings.TrimSuffix(strings.TrimSpace(in.Issuer), "/")
	if !strings.HasPrefix(in.Issuer, "https://") && !strings.HasPrefix(in.Issuer, "http://") {
		return badInput("the issuer must be an http or https URL, for example https://accounts.google.com")
	}
	in.ClientID = strings.TrimSpace(in.ClientID)
	if in.ClientID == "" {
		return badInput("enter the client ID")
	}
	if in.Label == "" {
		in.Label = "Sign in with SSO"
	}

	return s.save(ctx, actor, "oidc", oidcConfig{
		Issuer:      in.Issuer,
		ClientID:    in.ClientID,
		Label:       strings.TrimSpace(in.Label),
		Scopes:      []string{"openid", "email", "profile"},
		AllowSignup: in.AllowSignup,
	}, in.ClientSecret, func(stored []byte, hasSecret bool) (bool, error) {
		if !hasSecret {
			return false, badInput("enter the client secret")
		}
		var old oidcConfig
		if err := json.Unmarshal(stored, &old); err != nil {
			return false, err
		}
		// The token request sends the secret to whatever the issuer's
		// discovery document names.
		if old.Issuer != in.Issuer {
			return false, badInput(
				"enter the client secret again: the stored one is not sent to a different issuer")
		}
		return true, nil
	})
}

// ClearOIDC removes the stored provider, hiding the sign-in button.
func (s *Settings) ClearOIDC(ctx context.Context) error { return s.clear(ctx, "oidc") }

type accessConfig struct {
	Registration      string `json:"registration"`
	HouseholdCreation string `json:"household_creation"`
}

// AccessFromEnv reports which access fields a file pins, so the admin screen
// can show those read-only and still offer the rest.
func (s *Settings) AccessFromEnv() config.AccessEnv { return s.envAccess }

// Access returns who may join this instance.
//
// Three layers, narrowest first: the environment, then what an administrator
// saved, then the default. A field the environment does not name is still
// editable, which is why this is not the all-or-nothing swap SMTP and OIDC use.
func (s *Settings) Access(ctx context.Context) config.Access {
	effective := config.DefaultAccess()

	var stored accessConfig
	if _, ok := s.load(ctx, "access", &stored); ok {
		if stored.Registration != "" {
			effective.Registration = stored.Registration
		}
		if stored.HouseholdCreation != "" {
			effective.HouseholdCreation = stored.HouseholdCreation
		}
	}

	if s.envAccess.Registration != "" {
		effective.Registration = s.envAccess.Registration
	}
	if s.envAccess.HouseholdCreation != "" {
		effective.HouseholdCreation = s.envAccess.HouseholdCreation
	}
	return effective
}

// SaveAccess stores the access policy.
func (s *Settings) SaveAccess(ctx context.Context, actor uuid.UUID, in config.Access) error {
	switch in.Registration {
	case config.RegistrationOpen, config.RegistrationInvite, config.RegistrationClosed:
	default:
		return badInput("registration must be open, invite, or closed")
	}
	switch in.HouseholdCreation {
	case config.HouseholdCreationAnyone, config.HouseholdCreationAdmins:
		// Anyone means anyone with an account, which registration already
		// gates. It is not a second way in.
	default:
		return badInput("household creation must be anyone or admins")
	}

	// Refused per field, so pinning one in a file does not make the other
	// uneditable.
	if s.envAccess.Registration != "" && s.envAccess.Registration != in.Registration {
		return badInput("registration is set by the environment on this instance, so it cannot be changed here")
	}
	if s.envAccess.HouseholdCreation != "" && s.envAccess.HouseholdCreation != in.HouseholdCreation {
		return badInput("household creation is set by the environment on this instance, so it cannot be changed here")
	}

	return s.save(ctx, actor, "access", accessConfig{
		Registration:      in.Registration,
		HouseholdCreation: in.HouseholdCreation,
	}, "", nil)
}

func (s *Settings) load(ctx context.Context, name string, into any) (string, bool) {
	var row dbgen.InstanceSetting
	if err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		row, err = dbgen.New(tx).GetInstanceSetting(ctx, name)
		return err
	}); err != nil {
		return "", false
	}
	if err := json.Unmarshal(row.Config, into); err != nil {
		return "", false
	}
	if len(row.Secret) == 0 {
		return "", true
	}
	plain, err := s.cipher.Decrypt(row.Secret, []byte(name))
	if err != nil {
		return "", true
	}
	return string(plain), true
}

// save writes one setting.
//
// An empty secret asks to keep the stored one, which is how a field can be
// edited without the UI ever having to show a password back. keepSecret
// decides whether that is allowed, from the stored configuration and inside
// the transaction that writes, so the secret it approves is the one that
// stays. It is not called when a new secret is given.
func (s *Settings) save(
	ctx context.Context, actor uuid.UUID, name string, cfg any, secret string,
	keepSecret func(stored []byte, hasSecret bool) (bool, error),
) error {
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode %s settings: %w", name, err)
	}

	var sealed []byte
	if secret != "" {
		sealed, err = s.cipher.Encrypt([]byte(secret), []byte(name))
		if err != nil {
			return err
		}
	}

	if err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockInstanceSetting(ctx, name); err != nil {
			return err
		}
		keep := false
		if secret == "" && keepSecret != nil {
			row, err := q.GetInstanceSetting(ctx, name)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if keep, err = keepSecret(row.Config, len(row.Secret) > 0); err != nil {
				return err
			}
		}
		_, err := q.UpsertInstanceSetting(ctx, dbgen.UpsertInstanceSettingParams{
			Name: name, Config: encoded, Secret: sealed, UpdatedBy: &actor, KeepSecret: keep,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("save %s settings: the stored secret is gone", name)
		}
		return err
	}); err != nil {
		return err
	}
	s.notify()
	return nil
}

func (s *Settings) clear(ctx context.Context, name string) error {
	if err := s.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		// The lock a save holds from its secret check to its write. Without
		// it this delete lands between the two, and the save then stores the
		// setting with no secret.
		if err := q.LockInstanceSetting(ctx, name); err != nil {
			return err
		}
		_, err := q.DeleteInstanceSetting(ctx, name)
		return err
	}); err != nil {
		return err
	}
	s.notify()
	return nil
}
