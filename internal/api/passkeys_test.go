package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// addCredential writes a credential row directly.
//
// A real ceremony needs an authenticator, so the CRUD around one is covered by
// planting the row the ceremony would have written. What it cannot cover is
// the signature checking, which belongs to the WebAuthn library and is tested
// there.
func (c *client) addCredential(userID, name string) string {
	c.t.Helper()

	id := uuid.MustParse(userID)
	var out dbgen.WebauthnCredential
	err := c.srv.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		var err error
		out, err = dbgen.New(tx).AddWebAuthnCredential(
			context.Background(), dbgen.AddWebAuthnCredentialParams{
				UserID:          id,
				CredentialID:    []byte(uuid.NewString()),
				PublicKey:       []byte("not-a-real-key"),
				Name:            name,
				Transports:      []string{"usb"},
				Aaguid:          make([]byte, 16),
				AttestationType: "none",
			})
		return err
	})
	if err != nil {
		c.t.Fatalf("add credential: %v", err)
	}
	return out.ID.String()
}

func TestPasskeyRegistrationOptionsAreWellFormed(t *testing.T) {
	c := newTestServer(t)
	c.register()

	resp, body := c.do(http.MethodPost, "/api/v1/me/passkeys/begin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin = %d %v", resp.StatusCode, body)
	}

	options, ok := body["publicKey"].(map[string]any)
	if !ok {
		t.Fatalf("no publicKey in %v", body)
	}
	if options["challenge"] == "" || options["challenge"] == nil {
		t.Error("no challenge")
	}
	// The relying party id has to be the bare hostname, or the browser refuses
	// the ceremony outright.
	if rp, _ := options["rp"].(map[string]any); rp["id"] != "upkeepd.test" {
		t.Errorf("rp = %v, want id upkeepd.test", rp)
	}
	// The user handle is what a discoverable credential hands back to say who
	// is signing in, so it must be there even before one exists.
	if user, _ := options["user"].(map[string]any); user["id"] == nil {
		t.Errorf("user = %v, want an id", user)
	}
}

// TestPasskeyRegistrationRejectsRubbish covers the shape of a failure rather
// than a specific cause: a malformed response, a forged one, and an expired
// one must all look the same from outside.
func TestPasskeyRegistrationRejectsRubbish(t *testing.T) {
	c := newTestServer(t)
	c.register()

	if _, body := c.do(http.MethodPost, "/api/v1/me/passkeys/begin", nil); body == nil {
		t.Fatal("begin returned nothing")
	}

	resp, body := c.do(http.MethodPost, "/api/v1/me/passkeys/finish", map[string]any{
		"id": "nope", "type": "public-key",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("finish = %d %v, want 401", resp.StatusCode, body)
	}
	if code := body["error"].(map[string]any)["code"]; code != "passkey_rejected" {
		t.Errorf("code = %q, want passkey_rejected", code)
	}
}

// TestPasskeyChallengeIsRecordedAgainstTheUser covers how a ceremony is
// remembered between its two requests: bound to the account that started it,
// tagged with the ceremony it belongs to so a registration challenge cannot be
// spent at the endpoint that signs somebody in, and stored only as a hash.
func TestPasskeyChallengeIsRecordedAgainstTheUser(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	resp, body := c.do(http.MethodPost, "/api/v1/me/passkeys/begin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin = %d %v", resp.StatusCode, body)
	}
	challenge := body["publicKey"].(map[string]any)["challenge"].(string)
	if challenge == "" {
		t.Fatal("no challenge was issued")
	}

	var kinds []string
	var raw int64
	if err := c.srv.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		rows, err := tx.Query(context.Background(),
			`SELECT kind FROM auth_challenges WHERE user_id = $1`, uuid.MustParse(userID))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kind string
			if err := rows.Scan(&kind); err != nil {
				return err
			}
			kinds = append(kinds, kind)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Only the hash is stored, so reading the table hands nobody a usable
		// ceremony.
		return tx.QueryRow(context.Background(),
			`SELECT count(*) FROM auth_challenges WHERE encode(challenge_hash, 'escape') = $1`,
			challenge,
		).Scan(&raw)
	}); err != nil {
		t.Fatalf("read challenges: %v", err)
	}

	if len(kinds) != 1 || kinds[0] != "webauthn-register" {
		t.Errorf("challenges for this user = %v, want one webauthn-register", kinds)
	}
	if raw != 0 {
		t.Error("the challenge is stored in clear")
	}
}

func TestPasskeyListRenameAndRemove(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	if resp, keys := c.doList(http.MethodGet, "/api/v1/me/passkeys", nil); resp.StatusCode != http.StatusOK || len(keys) != 0 {
		t.Fatalf("initial list = %d %v, want 200 and none", resp.StatusCode, keys)
	}

	id := c.addCredential(userID, "YubiKey")
	second := c.addCredential(userID, "Phone")

	resp, keys := c.doList(http.MethodGet, "/api/v1/me/passkeys", nil)
	if resp.StatusCode != http.StatusOK || len(keys) != 2 {
		t.Fatalf("list = %d %v, want 200 and two", resp.StatusCode, keys)
	}
	// Neither the credential id nor the public key belongs in the response.
	for _, key := range keys {
		if _, leaked := key["public_key"]; leaked {
			t.Error("the public key is in the list response")
		}
		if _, leaked := key["credential_id"]; leaked {
			t.Error("the credential id is in the list response")
		}
	}

	if resp, body := c.do(http.MethodPatch, "/api/v1/me/passkeys/"+id, map[string]any{
		"name": "Desk key",
	}); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("rename = %d %v", resp.StatusCode, body)
	}
	_, keys = c.doList(http.MethodGet, "/api/v1/me/passkeys", nil)
	if keys[0]["name"] != "Desk key" {
		t.Errorf("name = %v, want Desk key", keys[0]["name"])
	}

	if resp, body := c.do(
		http.MethodDelete, "/api/v1/me/passkeys/"+second, nil,
	); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete = %d %v", resp.StatusCode, body)
	}
	if _, keys := c.doList(http.MethodGet, "/api/v1/me/passkeys", nil); len(keys) != 1 {
		t.Errorf("after delete = %v, want one", keys)
	}
}

func TestSSOAccountCanRemoveItsLastPasskey(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	passkeyID := c.addCredential(userID, "Phone")
	id := uuid.MustParse(userID)
	email := emailOf(t, c)

	if err := c.srv.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		if _, err := q.LinkOIDCIdentity(context.Background(), dbgen.LinkOIDCIdentityParams{
			UserID:  id,
			Issuer:  "https://id.example.com",
			Subject: uuid.NewString(),
			Email:   &email,
		}); err != nil {
			return err
		}
		_, err := tx.Exec(context.Background(), `DELETE FROM credentials WHERE user_id = $1`, id)
		return err
	}); err != nil {
		t.Fatalf("make SSO-only account: %v", err)
	}

	if resp, body := c.do(http.MethodDelete, "/api/v1/me/passkeys/"+passkeyID, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete last passkey = %d %v, want 204", resp.StatusCode, body)
	}
}

// TestPasskeysAreYourOwn is the authorization boundary: the routes take no
// user id, so naming another account's credential must find nothing rather
// than act on it.
func TestPasskeysAreYourOwn(t *testing.T) {
	owner := newTestServer(t)
	ownerID := owner.register()
	id := owner.addCredential(ownerID, "Owner key")

	other := newTestServer(t)
	other.register()

	if resp, _ := other.do(http.MethodPatch, "/api/v1/me/passkeys/"+id, map[string]any{
		"name": "Stolen",
	}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("rename someone else's = %d, want 404", resp.StatusCode)
	}
	if resp, _ := other.do(http.MethodDelete, "/api/v1/me/passkeys/"+id, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("delete someone else's = %d, want 404", resp.StatusCode)
	}

	if _, keys := owner.doList(http.MethodGet, "/api/v1/me/passkeys", nil); len(keys) != 1 || keys[0]["name"] != "Owner key" {
		t.Errorf("owner's keys = %v, want the original untouched", keys)
	}
}

// TestSecondFactorOptionsFollowTheAccount drives what the second-factor screen
// shows. It is asked on a half-authenticated session, so it must answer for
// the account behind the password rather than for the instance.
func TestSecondFactorOptionsFollowTheAccount(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()

	resp, body := c.do(http.MethodGet, "/api/v1/auth/2fa/options", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("options = %d %v", resp.StatusCode, body)
	}
	if body["passkey"] != false {
		t.Errorf("passkey = %v with no key registered, want false", body["passkey"])
	}

	c.addCredential(userID, "YubiKey")

	_, body = c.do(http.MethodGet, "/api/v1/auth/2fa/options", nil)
	if body["passkey"] != true {
		t.Errorf("passkey = %v with a key registered, want true", body["passkey"])
	}
}

// TestPasskeyLoginNamesNobody is what keeps the passwordless endpoint from
// becoming an account enumerator: it is unauthenticated, and the options it
// returns must not say which accounts exist.
func TestPasskeyLoginNamesNobody(t *testing.T) {
	c := newTestServer(t)

	resp, body := c.do(http.MethodPost, "/api/v1/auth/passkey/login/begin", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("begin = %d %v", resp.StatusCode, body)
	}
	options := body["publicKey"].(map[string]any)

	if allowed, present := options["allowCredentials"]; present {
		if list, _ := allowed.([]any); len(list) != 0 {
			t.Errorf("allowCredentials = %v, want none", list)
		}
	}
	// Required rather than preferred: this path opens a full session with no
	// password behind it, so presence alone must not be enough.
	if options["userVerification"] != "required" {
		t.Errorf("userVerification = %v, want required", options["userVerification"])
	}

	resp, body = c.do(http.MethodPost, "/api/v1/auth/passkey/login/finish", map[string]any{
		"id": "nope", "type": "public-key",
	})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("finish = %d %v, want 401", resp.StatusCode, body)
	}
}

// TestCapabilitiesReportPasskeys keeps the client from offering a flow this
// instance cannot serve.
func TestCapabilitiesReportPasskeys(t *testing.T) {
	c := newTestServer(t)
	c.register()

	_, body := c.do(http.MethodGet, "/api/v1/me", nil)
	caps, _ := body["capabilities"].(map[string]any)
	if caps["passkeys"] != true {
		t.Errorf("capabilities = %v, want passkeys true", caps)
	}

	_, body = c.do(http.MethodGet, "/api/v1/auth/options", nil)
	if body["passkeys"] != true {
		t.Errorf("auth options = %v, want passkeys true", body)
	}
}

// testPasskey is a software authenticator with one credential, enough to sign
// the assertion of a passwordless sign-in.
type testPasskey struct {
	key          *ecdsa.PrivateKey
	credentialID []byte
	userID       uuid.UUID
	signCount    uint32
}

// addPasskey plants a credential whose private key the test holds.
func (c *client) addPasskey(userID string) *testPasskey {
	c.t.Helper()
	ctx := context.Background()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		c.t.Fatalf("generate key: %v", err)
	}
	point, err := key.PublicKey.Bytes()
	if err != nil {
		c.t.Fatalf("encode public key: %v", err)
	}
	// An uncompressed point: 0x04, then X and Y, 32 bytes each.
	public, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		PublicKeyData: webauthncose.PublicKeyData{
			KeyType:   int64(webauthncose.EllipticKey),
			Algorithm: int64(webauthncose.AlgES256),
		},
		Curve:  int64(webauthncose.P256),
		XCoord: point[1:33],
		YCoord: point[33:],
	})
	if err != nil {
		c.t.Fatalf("encode COSE key: %v", err)
	}

	passkey := &testPasskey{key: key, credentialID: []byte(uuid.NewString()), userID: uuid.MustParse(userID)}
	if err := c.srv.db.Unscoped(ctx, func(tx pgx.Tx) error {
		_, err := dbgen.New(tx).AddWebAuthnCredential(ctx, dbgen.AddWebAuthnCredentialParams{
			UserID:          passkey.userID,
			CredentialID:    passkey.credentialID,
			PublicKey:       public,
			Name:            "Test passkey",
			Transports:      []string{"internal"},
			Aaguid:          make([]byte, 16),
			AttestationType: "none",
			Discoverable:    true,
		})
		return err
	}); err != nil {
		c.t.Fatalf("add passkey: %v", err)
	}
	return passkey
}

// assertion begins a passwordless sign-in and returns the signed response a
// browser would post to finish it.
func (c *client) assertion(passkey *testPasskey) map[string]any {
	c.t.Helper()

	resp, body := c.do(http.MethodPost, "/api/v1/auth/passkey/login/begin", nil)
	if resp.StatusCode != http.StatusOK {
		c.t.Fatalf("begin passkey login = %d %v", resp.StatusCode, body)
	}
	challenge := body["publicKey"].(map[string]any)["challenge"].(string)

	clientData := fmt.Appendf(nil,
		`{"type":"webauthn.get","challenge":%q,"origin":"https://upkeepd.test"}`, challenge)
	clientHash := sha256.Sum256(clientData)

	passkey.signCount++
	rpHash := sha256.Sum256([]byte("upkeepd.test"))
	const userPresentAndVerified = 0x05
	authData := append(rpHash[:], userPresentAndVerified)
	authData = binary.BigEndian.AppendUint32(authData, passkey.signCount)

	digest := sha256.Sum256(append(append([]byte{}, authData...), clientHash[:]...))
	signature, err := ecdsa.SignASN1(rand.Reader, passkey.key, digest[:])
	if err != nil {
		c.t.Fatalf("sign assertion: %v", err)
	}

	encode := base64.RawURLEncoding.EncodeToString
	return map[string]any{
		"id":    encode(passkey.credentialID),
		"rawId": encode(passkey.credentialID),
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    encode(clientData),
			"authenticatorData": encode(authData),
			"signature":         encode(signature),
			"userHandle":        encode(passkey.userID[:]),
		},
	}
}

func (c *client) sessionCount(userID string) int {
	c.t.Helper()
	var n int
	if err := c.db.Unscoped(context.Background(), func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(),
			`SELECT count(*) FROM sessions WHERE user_id = $1`, userID).Scan(&n)
	}); err != nil {
		c.t.Fatalf("count sessions: %v", err)
	}
	return n
}

// A passkey sign-in checks its assertion in one transaction and opens the
// session in the next. A credential reset that commits between the two must
// leave the sign-in with no session.
func TestPasskeyLoginAcrossACredentialResetOpensNoSession(t *testing.T) {
	c := newTestServer(t)
	userID := c.register()
	passkey := c.addPasskey(userID)
	browser := c.secondClient()
	// The expiry of a challenge is written from this clock, and the database
	// reads it against its own.
	c.clock.Set(time.Now())

	resp, body := browser.do(http.MethodPost, "/api/v1/auth/passkey/login/finish", browser.assertion(passkey))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("passkey login = %d %v, want 200, so this tests nothing", resp.StatusCode, body)
	}

	finish := browser.assertion(passkey)
	sessions := c.sessionCount(userID)
	c.whileUserLocked(userID,
		func(q *dbgen.Queries) error {
			ctx := context.Background()
			id := uuid.MustParse(userID)
			if err := q.DeleteUserWebAuthnCredentials(ctx, id); err != nil {
				return err
			}
			return q.BumpCredentialEpoch(ctx, id)
		},
		func() {
			resp, body = browser.do(http.MethodPost, "/api/v1/auth/passkey/login/finish", finish)
		})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("passkey login across a reset = %d %v, want 401", resp.StatusCode, body)
	}
	if got := c.sessionCount(userID); got != sessions {
		t.Errorf("sessions after the reset = %d, want %d", got, sessions)
	}
}
