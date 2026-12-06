package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/MysticRyuujin/upkeepd/internal/auth"
	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

var (
	// ErrPasskeysUnavailable means the instance cannot offer them at all,
	// which on a correct deployment only happens without https.
	ErrPasskeysUnavailable = errors.New("passkeys are not available on this instance")

	// ErrPasskeyRejected covers every way a ceremony can fail: a wrong
	// origin, a bad signature, an expired challenge, an unknown credential.
	// One error, because none of them is the user's to fix and telling them
	// apart would describe the account to whoever is guessing.
	ErrPasskeyRejected = errors.New("that passkey was not accepted")

	// ErrPasskeyCloned is separate because it is worth acting on: the private
	// key is supposed to be extractable from no authenticator, so a counter
	// that went backwards says a copy exists.
	ErrPasskeyCloned = errors.New("that security key may have been copied")

	// ErrPasskeyLast guards the passwordless path from locking someone out.
	ErrPasskeyLast = errors.New("that is the only way left to sign in to this account")
)

// Challenge kinds, sharing auth_challenges with the SSO flow. Kept apart so a
// challenge issued for one ceremony cannot be spent on another: a
// registration challenge answered at the login endpoint would otherwise add a
// credential to whichever account the assertion named.
const (
	challengeKindPasskeyRegister = "webauthn-register"
	challengeKindPasskeyLogin    = "webauthn-login"
	challengeKindPasskeySecond   = "webauthn-second-factor"
)

// passkeyChallengeLifetime bounds a half-finished ceremony. Long enough to
// find a security key in a drawer, short enough that an abandoned one is not
// still answerable later.
const passkeyChallengeLifetime = 5 * time.Minute

// maxPasskeyResponse caps a ceremony response. An attestation object with a
// certificate chain is a few kilobytes; nothing legitimate approaches this.
const maxPasskeyResponse = 64 << 10

// Passkeys owns WebAuthn: passkeys that replace a password, and security keys
// that stand as a second factor after one.
//
// Both are the same credential and the same ceremony. What separates them is
// where the ceremony sits in the sign-in: a passkey that verified its user is
// two factors by itself, so it opens a session on its own, while a key tapped
// after a password only has to prove presence.
type Passkeys struct {
	db       *store.Pool
	rp       *webauthn.WebAuthn
	accounts *Accounts
	clock    domain.Clock
}

// NewPasskeys builds the service. A nil relying party produces one whose
// methods all report ErrPasskeysUnavailable, which is what an instance served
// over plain http gets: the browser refuses WebAuthn outside a secure context,
// so there is nothing to offer.
func NewPasskeys(db *store.Pool, rp *webauthn.WebAuthn, accounts *Accounts, clock domain.Clock) *Passkeys {
	if clock == nil {
		clock = domain.SystemClock()
	}
	return &Passkeys{db: db, rp: rp, accounts: accounts, clock: clock}
}

// Configured reports whether this instance can offer passkeys.
func (p *Passkeys) Configured() bool { return p != nil && p.rp != nil }

func (p *Passkeys) require() error {
	if !p.Configured() {
		return ErrPasskeysUnavailable
	}
	return nil
}

// passkeyUser adapts an account to what the WebAuthn library asks for.
//
// The handle is the account's uuid rather than a random value: it is already
// stable and already unique, and it is what a discoverable credential hands
// back to say who is signing in.
type passkeyUser struct {
	user        dbgen.User
	credentials []webauthn.Credential
}

func (u passkeyUser) WebAuthnID() []byte                         { return u.user.ID[:] }
func (u passkeyUser) WebAuthnName() string                       { return u.user.Email }
func (u passkeyUser) WebAuthnDisplayName() string                { return u.user.DisplayName }
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func credentialFromRow(row dbgen.WebauthnCredential) webauthn.Credential {
	transports := make([]protocol.AuthenticatorTransport, 0, len(row.Transports))
	for _, t := range row.Transports {
		transports = append(transports, protocol.AuthenticatorTransport(t))
	}
	return webauthn.Credential{
		ID:              row.CredentialID,
		PublicKey:       row.PublicKey,
		AttestationType: row.AttestationType,
		Transport:       transports,
		Flags: webauthn.CredentialFlags{
			UserPresent: true,
			// Backup eligibility is fixed for the life of a credential, and
			// the library refuses an assertion whose flag disagrees with the
			// stored one. Round-tripping it faithfully is what makes that
			// check meaningful rather than an obstacle.
			BackupEligible: row.BackupEligible,
			BackupState:    row.BackupState,
		},
		Authenticator: webauthn.Authenticator{
			AAGUID:    row.Aaguid,
			SignCount: uint32(row.SignCount),
		},
	}
}

// loadUser reads an account and its credentials inside an open transaction.
func loadPasskeyUser(ctx context.Context, q *dbgen.Queries, userID uuid.UUID) (passkeyUser, error) {
	user, err := q.GetUserByID(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return passkeyUser{}, ErrNotFound
	}
	if err != nil {
		return passkeyUser{}, err
	}
	rows, err := q.ListWebAuthnCredentials(ctx, userID)
	if err != nil {
		return passkeyUser{}, err
	}
	out := passkeyUser{user: user, credentials: make([]webauthn.Credential, 0, len(rows))}
	for _, row := range rows {
		out.credentials = append(out.credentials, credentialFromRow(row))
	}
	return out, nil
}

// saveChallenge stores the ceremony state, keyed on a hash of the challenge.
//
// The challenge is what the response carries back in its client data, so it
// needs no handle threaded through the browser. Storing only its hash keeps
// the same property as every other token here: reading the table does not
// hand anyone a usable ceremony.
func (p *Passkeys) saveChallenge(
	ctx context.Context, kind string, userID *uuid.UUID, session *webauthn.SessionData,
) error {
	payload, err := json.Marshal(session)
	if err != nil {
		return err
	}
	return p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		return dbgen.New(tx).CreateAuthChallenge(ctx, dbgen.CreateAuthChallengeParams{
			ChallengeHash: auth.HashToken(session.Challenge),
			Kind:          kind,
			UserID:        userID,
			Payload:       payload,
			ExpiresAt: pgtype.Timestamptz{
				Time: p.clock.Now().Add(passkeyChallengeLifetime), Valid: true,
			},
		})
	})
}

// takeChallenge consumes the ceremony state a response answers.
//
// Consuming deletes, so a replayed response finds nothing. The challenge is
// read from the response only to find the row; the library then checks that
// the stored challenge is the one that was signed, so a forged lookup key
// buys nothing.
func takeChallenge(
	ctx context.Context, q *dbgen.Queries, kind, challenge string,
) (webauthn.SessionData, *uuid.UUID, error) {
	row, err := q.ConsumeAuthChallenge(ctx, dbgen.ConsumeAuthChallengeParams{
		ChallengeHash: auth.HashToken(challenge),
		Kind:          kind,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return webauthn.SessionData{}, nil, ErrPasskeyRejected
	}
	if err != nil {
		return webauthn.SessionData{}, nil, err
	}
	var session webauthn.SessionData
	if err := json.Unmarshal(row.Payload, &session); err != nil {
		return webauthn.SessionData{}, nil, err
	}
	return session, row.UserID, nil
}

// BeginRegistration starts adding a passkey to the signed-in account.
func (p *Passkeys) BeginRegistration(
	ctx context.Context, user dbgen.User,
) (*protocol.CredentialCreation, error) {
	if err := p.require(); err != nil {
		return nil, err
	}

	var pu passkeyUser
	if err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		pu, err = loadPasskeyUser(ctx, dbgen.New(tx), user.ID)
		return err
	}); err != nil {
		return nil, err
	}

	options, session, err := p.rp.BeginRegistration(pu,
		// Preferred rather than required, so one flow covers both things
		// people mean by this: a phone or password manager makes a
		// discoverable passkey and can sign in with no username, while an
		// older security key that cannot store one still registers and still
		// works as a second factor.
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementPreferred),
		webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationPreferred,
		}),
		// Registering the same authenticator twice produces a second
		// credential that does the same job under a different name. The
		// exclusion list makes the browser say so instead.
		webauthn.WithExclusions(webauthn.Credentials(pu.credentials).CredentialDescriptors()),
		// credProps is how the authenticator reports whether what it made is
		// discoverable, which is the difference between an account that can
		// sign in without a password and one that cannot.
		webauthn.WithExtensions(webauthn.WithExtensionCredProps()),
	)
	if err != nil {
		return nil, fmt.Errorf("begin passkey registration: %w", err)
	}
	if err := p.saveChallenge(ctx, challengeKindPasskeyRegister, &user.ID, session); err != nil {
		return nil, err
	}
	return options, nil
}

// FinishRegistration stores the credential the authenticator produced.
func (p *Passkeys) FinishRegistration(
	ctx context.Context, user dbgen.User, name string, body io.Reader,
) (dbgen.WebauthnCredential, error) {
	if err := p.require(); err != nil {
		return dbgen.WebauthnCredential{}, err
	}

	parsed, err := protocol.ParseCredentialCreationResponseBody(io.LimitReader(body, maxPasskeyResponse))
	if err != nil {
		return dbgen.WebauthnCredential{}, ErrPasskeyRejected
	}

	var out dbgen.WebauthnCredential
	err = p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		session, owner, err := takeChallenge(
			ctx, q, challengeKindPasskeyRegister, parsed.Response.CollectedClientData.Challenge)
		if err != nil {
			return err
		}
		// The challenge was issued to one account. Answering it while signed
		// in as another must not move the credential across.
		if owner == nil || *owner != user.ID {
			return ErrPasskeyRejected
		}
		if _, err := requireEpoch(ctx, q, user); err != nil {
			return err
		}

		pu, err := loadPasskeyUser(ctx, q, user.ID)
		if err != nil {
			return err
		}

		credential, err := p.rp.CreateCredential(pu, session, parsed)
		if err != nil {
			return ErrPasskeyRejected
		}

		transports := make([]string, 0, len(credential.Transport))
		for _, t := range credential.Transport {
			transports = append(transports, string(t))
		}

		out, err = q.AddWebAuthnCredential(ctx, dbgen.AddWebAuthnCredentialParams{
			UserID:          user.ID,
			CredentialID:    credential.ID,
			PublicKey:       credential.PublicKey,
			SignCount:       int64(credential.Authenticator.SignCount),
			Name:            passkeyName(name),
			Transports:      transports,
			Aaguid:          credential.Authenticator.AAGUID,
			AttestationType: credential.AttestationType,
			BackupEligible:  credential.Flags.BackupEligible,
			BackupState:     credential.Flags.BackupState,
			Discoverable:    credential.Extensions.RK != nil && *credential.Extensions.RK,
		})
		if isUniqueViolation(err) {
			// credential_id is unique across the instance, not per account, so
			// this fires for another account's credential too. The wording
			// stays neutral rather than claiming it is on this one, which
			// would be wrong and would say where it is.
			return badInput("that authenticator is already registered")
		}
		return err
	})
	return out, err
}

func passkeyName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Passkey"
	}
	if len([]rune(name)) > 60 {
		name = string([]rune(name)[:60])
	}
	return name
}

// BeginLogin starts a sign-in with no account named yet.
//
// The credential itself says who is signing in, so there is no email to send
// first and nothing here reveals whether any given account exists.
func (p *Passkeys) BeginLogin(ctx context.Context) (*protocol.CredentialAssertion, error) {
	if err := p.require(); err != nil {
		return nil, err
	}

	options, session, err := p.rp.BeginDiscoverableLogin(
		// Required, not preferred: this path opens a full session with no
		// password behind it, so the authenticator has to have checked a PIN
		// or a biometric. Presence alone would make a found security key
		// enough to sign in as its owner.
		webauthn.WithUserVerification(protocol.VerificationRequired),
	)
	if err != nil {
		return nil, fmt.Errorf("begin passkey login: %w", err)
	}
	if err := p.saveChallenge(ctx, challengeKindPasskeyLogin, nil, session); err != nil {
		return nil, err
	}
	return options, nil
}

// FinishLogin completes a passwordless sign-in and opens a session.
func (p *Passkeys) FinishLogin(
	ctx context.Context, body io.Reader, ip netip.Addr, userAgent string,
) (LoginResult, error) {
	if err := p.require(); err != nil {
		return LoginResult{}, err
	}

	parsed, err := protocol.ParseCredentialRequestResponseBody(io.LimitReader(body, maxPasskeyResponse))
	if err != nil {
		return LoginResult{}, ErrPasskeyRejected
	}

	var user dbgen.User
	if err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		session, _, err := takeChallenge(
			ctx, q, challengeKindPasskeyLogin, parsed.Response.CollectedClientData.Challenge)
		if err != nil {
			return err
		}

		// The handler runs inside validation and inside this transaction, so
		// the account it resolves is read under the same snapshot the
		// credential is checked against.
		matched, credential, err := p.rp.ValidatePasskeyLogin(
			func(rawID, userHandle []byte) (webauthn.User, error) {
				id, err := uuid.FromBytes(userHandle)
				if err != nil {
					return nil, ErrPasskeyRejected
				}
				pu, err := loadPasskeyUser(ctx, q, id)
				if err != nil {
					return nil, err
				}
				return pu, nil
			}, session, parsed)
		if err != nil {
			return ErrPasskeyRejected
		}

		resolved, ok := matched.(passkeyUser)
		if !ok {
			return ErrPasskeyRejected
		}
		user = resolved.user
		// A disabled account must not be reachable by a credential that
		// predates the administrator disabling it.
		if user.DisabledAt.Valid {
			return ErrPasskeyRejected
		}
		return recordPasskeyUse(ctx, q, user.ID, credential)
	}); err != nil {
		return LoginResult{}, err
	}

	// User verification was required of the ceremony, so this credential is
	// already both factors: something held and something known or measured.
	// A TOTP prompt on top of it would add nothing.
	res, err := p.accounts.StartSession(ctx, user, ip, userAgent)
	if errors.Is(err, ErrSessionInvalid) {
		// The credential was revoked between the ceremony and here.
		return LoginResult{}, ErrPasskeyRejected
	}
	return res, err
}

// BeginSecondFactor starts a security-key check for a half-authenticated
// session, as an alternative to typing a TOTP code.
func (p *Passkeys) BeginSecondFactor(
	ctx context.Context, user dbgen.User,
) (*protocol.CredentialAssertion, error) {
	if err := p.require(); err != nil {
		return nil, err
	}

	var pu passkeyUser
	if err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		pu, err = loadPasskeyUser(ctx, dbgen.New(tx), user.ID)
		return err
	}); err != nil {
		return nil, err
	}
	if len(pu.credentials) == 0 {
		return nil, ErrPasskeyRejected
	}

	options, session, err := p.rp.BeginLogin(pu,
		// Presence is enough here. The password was the first factor, so this
		// only has to prove the key is in the room, and demanding a PIN would
		// turn away the plain security keys this path exists for.
		webauthn.WithUserVerification(protocol.VerificationPreferred),
	)
	if err != nil {
		return nil, fmt.Errorf("begin second factor: %w", err)
	}
	if err := p.saveChallenge(ctx, challengeKindPasskeySecond, &user.ID, session); err != nil {
		return nil, err
	}
	return options, nil
}

// FinishSecondFactor completes a half-authenticated session with a key.
func (p *Passkeys) FinishSecondFactor(
	ctx context.Context, sessionSecret string, user dbgen.User, body io.Reader,
) error {
	if err := p.require(); err != nil {
		return err
	}

	parsed, err := protocol.ParseCredentialRequestResponseBody(io.LimitReader(body, maxPasskeyResponse))
	if err != nil {
		return ErrPasskeyRejected
	}

	return p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		session, owner, err := takeChallenge(
			ctx, q, challengeKindPasskeySecond, parsed.Response.CollectedClientData.Challenge)
		if err != nil {
			return err
		}
		if owner == nil || *owner != user.ID {
			return ErrPasskeyRejected
		}

		pu, err := loadPasskeyUser(ctx, q, user.ID)
		if err != nil {
			return err
		}

		credential, err := p.rp.ValidateLogin(pu, session, parsed)
		if err != nil {
			return ErrPasskeyRejected
		}
		if err := recordPasskeyUse(ctx, q, user.ID, credential); err != nil {
			return err
		}
		return q.SatisfySessionMFA(ctx, auth.HashToken(sessionSecret))
	})
}

// recordPasskeyUse advances the counter and refuses a credential that looks
// copied.
//
// The counter is the only clone signal WebAuthn offers: a private key should
// exist on exactly one authenticator, so a count that did not move forward
// means either a replay or a second copy of the key. Authenticators that keep
// no counter report zero every time, and the library reads that as "no
// information" rather than as a clone.
func recordPasskeyUse(
	ctx context.Context, q *dbgen.Queries, userID uuid.UUID, credential *webauthn.Credential,
) error {
	if credential.Authenticator.CloneWarning {
		return ErrPasskeyCloned
	}
	_, err := q.RecordWebAuthnUse(ctx, dbgen.RecordWebAuthnUseParams{
		UserID:       userID,
		CredentialID: credential.ID,
		SignCount:    int64(credential.Authenticator.SignCount),
	})
	return err
}

// List returns the account's registered authenticators.
func (p *Passkeys) List(ctx context.Context, userID uuid.UUID) ([]dbgen.WebauthnCredential, error) {
	var out []dbgen.WebauthnCredential
	err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).ListWebAuthnCredentials(ctx, userID)
		return err
	})
	return out, err
}

// Rename relabels one authenticator, so a list of four is navigable.
func (p *Passkeys) Rename(ctx context.Context, userID, id uuid.UUID, name string) error {
	return p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		n, err := dbgen.New(tx).RenameWebAuthnCredential(ctx, dbgen.RenameWebAuthnCredentialParams{
			UserID: userID, ID: id, Name: passkeyName(name),
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// Delete removes one authenticator.
//
// It refuses to remove the last one from an account that has no password or
// linked SSO identity. Removing it would leave nothing to sign in with.
func (p *Passkeys) Delete(ctx context.Context, userID, id uuid.UUID) error {
	return p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if err := q.LockUser(ctx, userID); err != nil {
			return err
		}

		remaining, err := q.CountWebAuthnCredentials(ctx, userID)
		if err != nil {
			return err
		}
		if remaining <= 1 {
			if _, err := q.GetCredentials(ctx, userID); errors.Is(err, pgx.ErrNoRows) {
				identities, err := q.CountOIDCIdentities(ctx, userID)
				if err != nil {
					return err
				}
				if identities == 0 {
					return ErrPasskeyLast
				}
			} else if err != nil {
				return err
			}
		}

		n, err := q.DeleteWebAuthnCredential(ctx, dbgen.DeleteWebAuthnCredentialParams{
			UserID: userID, ID: id,
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// HasCredentials reports whether the account can use a key as a second factor,
// so the sign-in screen offers it only when it would work.
func (p *Passkeys) HasCredentials(ctx context.Context, userID uuid.UUID) (bool, error) {
	var n int64
	err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		n, err = dbgen.New(tx).CountWebAuthnCredentials(ctx, userID)
		return err
	})
	return n > 0, err
}
