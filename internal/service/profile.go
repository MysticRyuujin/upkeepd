package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/MysticRyuujin/upkeepd/internal/domain"
	"github.com/MysticRyuujin/upkeepd/internal/notify"
	"github.com/MysticRyuujin/upkeepd/internal/store"
	"github.com/MysticRyuujin/upkeepd/internal/store/dbgen"
)

// maxAvatarBytes bounds a profile picture. Generous for a photo, small enough
// that the data volume cannot be filled one account at a time.
const maxAvatarBytes = 2 << 20

var avatarTypes = map[string]string{
	"image/jpeg": ".jpg",
	"image/png":  ".png",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// Profiles owns a user's own account: their name, their address, their
// picture. Distinct from Admin, which is about other people's accounts.
type Profiles struct {
	db    *store.Pool
	clock domain.Clock
	root  string
	// client fetches a picture from an identity provider. The SSRF guard is
	// not optional here: a provider that lets its users edit their own profile
	// lets them put an internal URL in the picture claim, and a plain client
	// would follow it, and any redirect from it, from inside the network.
	client *notify.SafeClient
	// configuredEmail is the normalized UPKEEPD_ADMIN_EMAIL, or empty.
	configuredEmail string
}

// WithConfiguredAdmin reserves the address the deployment names as its
// administrator, so no account can change its own address to it.
func (p *Profiles) WithConfiguredAdmin(email string) (*Profiles, error) {
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return nil, fmt.Errorf("configured administrator: %w", err)
	}
	p.configuredEmail = normalized
	return p, nil
}

// NewProfiles builds the service, rooted where avatars are written.
func NewProfiles(db *store.Pool, clock domain.Clock, dir string) (*Profiles, error) {
	if clock == nil {
		clock = domain.SystemClock()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("avatar directory %s: %w", dir, err)
	}
	return &Profiles{
		db:     db,
		clock:  clock,
		root:   dir,
		client: notify.NewSafeClient(10*time.Second, false),
	}, nil
}

var (
	ErrAvatarTooLarge = errors.New("that image is too large")
	ErrAvatarType     = errors.New("that image type is not accepted")
	ErrEmailUnchanged = errors.New("that is already your email address")
)

// Update renames the account, changes its address, or both. A nil field is
// left alone. Both changes apply in one transaction, so a refused address
// does not leave the new name behind.
//
// confirm says whether a confirmation link can be mailed. When it can, the new
// address is only recorded as pending, and the account keeps its current
// address until the link is followed: an address nobody has proved reachable
// must not become the one a password reset or an SSO sign-in matches on.
//
// A link is mailed at most once in LinkResendInterval. A change that needs a
// second link inside that interval is refused with ErrLinkJustSent.
//
// When no link can be sent the change applies at once and starts unverified,
// whatever the old address was. Carrying the old flag across would let a typo
// silently become "verified".
func (p *Profiles) Update(
	ctx context.Context, user dbgen.User, displayName, emailIn *string, confirm bool,
) (dbgen.User, error) {
	var name, email string
	var err error
	if displayName != nil {
		if name, err = requiredText(*displayName, "display name", 200); err != nil {
			return dbgen.User{}, err
		}
	}
	if emailIn != nil {
		if email, err = NormalizeEmail(*emailIn); err != nil {
			return dbgen.User{}, err
		}
		if isReservedEmail(p.configuredEmail, email) {
			return dbgen.User{}, ErrEmailReserved
		}
	}

	var out dbgen.User
	err = p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		if displayName != nil {
			var err error
			out, err = q.UpdateProfile(ctx, dbgen.UpdateProfileParams{ID: user.ID, DisplayName: name})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
		}
		if emailIn == nil {
			return nil
		}

		// The address is what a reset link and an SSO sign-in match on, so
		// changing it is a credential write. The user row is locked before
		// the tokens below, the same order VerifyEmail takes.
		current, err := requireEpoch(ctx, q, user)
		if err != nil {
			return err
		}
		unchanged := strings.EqualFold(strings.TrimSpace(current.Email), email)
		if unchanged && current.PendingEmail == nil {
			return ErrEmailUnchanged
		}

		switch {
		case unchanged:
			// Naming the current address withdraws a change that is waiting.
			out, err = q.SetPendingEmail(ctx, dbgen.SetPendingEmailParams{ID: user.ID})
		case confirm:
			if err := linkJustSent(ctx, q, user.ID, p.clock.Now()); err != nil {
				return err
			}
			// A pending address is not unique, so the index cannot refuse one
			// that another account already holds.
			if _, err := q.GetUserByEmail(ctx, email); err == nil {
				return ErrEmailTaken
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			out, err = q.SetPendingEmail(ctx, dbgen.SetPendingEmailParams{
				ID: user.ID, PendingEmail: &email,
			})
		default:
			out, err = q.UpdateEmail(ctx, dbgen.UpdateEmailParams{ID: user.ID, Email: email})
			if isUniqueViolation(err) {
				return ErrEmailTaken
			}
		}
		if err != nil {
			return err
		}

		// Retire the links already in flight. A confirmation link for an
		// earlier request proves nothing about this one, and a password reset
		// sent to an address the account no longer uses should not still
		// open it.
		var purposes []dbgen.TokenPurpose
		// A withdrawal keeps a link that was just sent, because the age of
		// that link is what limits the next message. The link itself is dead:
		// the account no longer carries its address.
		justSent := false
		if unchanged {
			err := linkJustSent(ctx, q, user.ID, p.clock.Now())
			if err != nil && !errors.Is(err, ErrLinkJustSent) {
				return err
			}
			justSent = err != nil
		}
		if !justSent {
			purposes = append(purposes, dbgen.TokenPurposeEmailVerify)
		}
		if !unchanged && !confirm {
			purposes = append(purposes, dbgen.TokenPurposePasswordReset)
		}
		for _, purpose := range purposes {
			if _, err := q.DeleteAuthTokensFor(ctx, dbgen.DeleteAuthTokensForParams{
				UserID: &user.ID, Purpose: purpose,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// SetAvatar stores a profile picture.
func (p *Profiles) SetAvatar(
	ctx context.Context, userID uuid.UUID, contentType string, body io.Reader,
) error {
	ext, ok := avatarTypes[strings.ToLower(strings.TrimSpace(contentType))]
	if !ok {
		return fmt.Errorf("%w: %s. Accepted: JPEG, PNG, WebP, GIF", ErrAvatarType, contentType)
	}

	// The name carries a content hash, so replacing a picture writes a new
	// path and a cached copy of the old one is never mistaken for the new.
	buffered, sum, err := p.readCapped(body)
	if err != nil {
		return err
	}
	name := userID.String() + "-" + sum[:16] + ext
	full := filepath.Join(p.root, name)

	if err := os.WriteFile(full, buffered, 0o600); err != nil {
		return fmt.Errorf("write avatar: %w", err)
	}

	var previous *string
	err = p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)
		current, err := q.GetUserByID(ctx, userID)
		if err != nil {
			return err
		}
		previous = current.AvatarPath
		return q.SetAvatar(ctx, dbgen.SetAvatarParams{
			ID: userID, AvatarPath: &name, AvatarContentType: &contentType,
		})
	})
	if err != nil {
		_ = os.Remove(full)
		return err
	}

	// The row is what makes a file real, so the old one is only removed once
	// the new one is committed.
	if previous != nil && *previous != name {
		_ = os.Remove(p.pathFor(*previous))
	}
	return nil
}

func (p *Profiles) readCapped(body io.Reader) ([]byte, string, error) {
	// One byte past the limit is enough to know the file is over it.
	buffered, err := io.ReadAll(io.LimitReader(body, maxAvatarBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read avatar: %w", err)
	}
	if len(buffered) > maxAvatarBytes {
		return nil, "", fmt.Errorf("%w: the limit is 2 MB", ErrAvatarTooLarge)
	}
	if len(buffered) == 0 {
		return nil, "", badInput("the image is empty")
	}
	sum := sha256.Sum256(buffered)
	return buffered, hex.EncodeToString(sum[:]), nil
}

// OpenAvatar returns the stored picture.
func (p *Profiles) OpenAvatar(ctx context.Context, userID uuid.UUID) (io.ReadSeekCloser, string, error) {
	var user dbgen.User
	if err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		var err error
		user, err = dbgen.New(tx).GetUserByID(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return err
	}); err != nil {
		return nil, "", err
	}
	if user.AvatarPath == nil || user.AvatarContentType == nil {
		return nil, "", ErrNotFound
	}

	f, err := os.Open(p.pathFor(*user.AvatarPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	return f, *user.AvatarContentType, nil
}

// ClearAvatar removes the picture.
func (p *Profiles) ClearAvatar(ctx context.Context, userID uuid.UUID) error {
	var previous *string
	err := p.db.Unscoped(ctx, func(tx pgx.Tx) error {
		q := dbgen.New(tx)

		// Read before writing. The update cannot report the path it cleared,
		// because RETURNING yields the post-update row and its avatar_path is
		// the null just written.
		current, err := q.GetUserByID(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		previous = current.AvatarPath

		n, err := q.ClearAvatar(ctx, userID)
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The row is gone, so the file is already unreachable. Removing it after
	// the commit means a failure leaves a stray byte, not a broken reference.
	if previous != nil {
		_ = os.Remove(p.pathFor(*previous))
	}
	return nil
}

// ImportAvatarFromURL fetches a picture an identity provider supplied.
//
// The URL arrives inside a verified ID token, but "verified" only means the
// provider signed it: on a provider where users edit their own profile, the
// picture claim is user-controlled. So the fetch goes through the SSRF guard,
// which refuses private destinations and re-checks every redirect rather than
// trusting the first hop.
//
// Fetched once here rather than linked from the page: linking would leak every
// viewer's address to the provider and be blocked by the content security
// policy anyway. A failure is not worth surfacing, because the sign-in itself
// succeeded and an avatar is decoration.
func (p *Profiles) ImportAvatarFromURL(ctx context.Context, userID uuid.UUID, pictureURL string) error {
	if pictureURL == "" || !strings.HasPrefix(pictureURL, "https://") {
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pictureURL, nil)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("provider returned %s for the profile picture", resp.Status)
	}
	contentType := resp.Header.Get("Content-Type")
	if i := strings.IndexByte(contentType, ';'); i >= 0 {
		contentType = strings.TrimSpace(contentType[:i])
	}
	return p.SetAvatar(ctx, userID, contentType, resp.Body)
}

// pathFor resolves a stored name under the root, refusing anything that
// escapes it. Names are generated here, never supplied, but a corrupted row
// must not be able to read an arbitrary file.
func (p *Profiles) pathFor(name string) string {
	clean := filepath.Clean(filepath.Join(p.root, filepath.Base(name)))
	if !strings.HasPrefix(clean, filepath.Clean(p.root)+string(os.PathSeparator)) {
		return filepath.Join(p.root, "refused")
	}
	return clean
}
