package users_services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"obzly/internal/cache"
	users_models "obzly/internal/features/users/models"
	users_repositories "obzly/internal/features/users/repositories"
	"obzly/internal/util/leaderlock"
	"obzly/internal/util/logger"
)

// Browser sessions: the web UI keeps a short access token in memory only and
// renews it with a refresh token held in an HttpOnly cookie, so an injected
// script can't read a long-lived credential. API clients, the CLI and the
// control plane's Site tokens keep using plain bearer tokens.
const (
	// BrowserAccessTokenTTL is a browser access token's life; the UI refreshes it
	// shortly before it ends.
	BrowserAccessTokenTTL = 15 * time.Minute
	// refreshReuseGrace: a rotated token presented again this soon is two tabs
	// refreshing at once, not a copied token.
	refreshReuseGrace = 30 * time.Second
	// expiredRefreshKept: expired families are deleted after this, kept a while
	// so a late reuse is still recognised as one.
	expiredRefreshKept = 7 * 24 * time.Hour
)

// ErrRefreshInvalid: the refresh token is unknown, expired, revoked or reused;
// the browser has to sign in again.
var ErrRefreshInvalid = errors.New("your session has ended, please sign in again")

// BrowserSession is what a browser gets at sign-in and on each refresh.
type BrowserSession struct {
	AccessToken string
	// RefreshToken goes only into the HttpOnly cookie.
	RefreshToken     string
	RefreshExpiresAt time.Time
	UserID           uuid.UUID
	Email            string
}

var sessionRefreshRepository = &users_repositories.SessionRefreshRepository{}

// reservedClaims are set on every access token; the rest of a sign-in's claims
// (auth_origin, amr) carry over to the session's refreshed access tokens.
var reservedClaims = map[string]bool{
	"sub": true, "exp": true, "iat": true, "jti": true, "role": true, "passwordCreationTime": true,
	"nbf": true, AuthTimeClaim: true,
}

// StartBrowserSession turns a session token just issued by a sign-in (or, with
// replaceSource, a long-lived token a browser kept from before browser sessions
// existed) into a browser session. The session keeps the token's sign-in time,
// claims and expiry, so it never outlives what the sign-in granted.
func (s *UserService) StartBrowserSession(sessionToken string, replaceSource bool) (*BrowserSession, error) {
	user, claims, err := s.GetUserAndClaimsFromToken(sessionToken)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(accessTokenTTL)
	if exp, ok := claims["exp"].(float64); ok {
		expiresAt = time.Unix(int64(exp), 0).UTC()
	}
	signedInAt := SessionSignedInAt(claims)
	if signedInAt.IsZero() {
		signedInAt = now
	}

	extra := users_models.SessionClaims{}
	for name, value := range claims {
		if !reservedClaims[name] {
			extra[name] = value
		}
	}

	familyID := uuid.New()
	session, err := s.issueRefreshToken(user, familyID, signedInAt, extra, expiresAt)
	if err != nil {
		return nil, err
	}

	if replaceSource {
		// The browser's old token is exchanged once; it must not stay usable.
		if err := s.SignOut(sessionToken); err != nil {
			logger.GetLogger().Warn("Failed to revoke a token exchanged for a browser session", "error", err)
		}
	}
	return session, nil
}

// RefreshBrowserSession rotates the refresh token: the presented one is used
// up and a new one is returned with a new access token. A token presented
// again after refreshReuseGrace ends the whole session, since someone else
// has a copy.
func (s *UserService) RefreshBrowserSession(rawRefreshToken string) (*BrowserSession, error) {
	if rawRefreshToken == "" {
		return nil, ErrRefreshInvalid
	}
	stored, err := sessionRefreshRepository.GetByHash(hashRefreshToken(rawRefreshToken))
	if err != nil {
		return nil, fmt.Errorf("%w: failed to read the session: %w", ErrAuthUnavailable, err)
	}
	now := time.Now().UTC()
	if stored == nil || stored.RevokedAt != nil || !now.Before(stored.FamilyExpiresAt) {
		return nil, ErrRefreshInvalid
	}

	consumed, err := sessionRefreshRepository.MarkUsed(stored.ID, now)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to update the session: %w", ErrAuthUnavailable, err)
	}
	if !consumed {
		// Read again: another tab may have used it since the first read.
		stored, err = sessionRefreshRepository.GetByHash(stored.TokenHash)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to read the session: %w", ErrAuthUnavailable, err)
		}
		if stored == nil || stored.RevokedAt != nil {
			return nil, ErrRefreshInvalid
		}
		if stored.UsedAt == nil || now.Sub(*stored.UsedAt) > refreshReuseGrace {
			s.endReusedFamily(stored, now)
			return nil, ErrRefreshInvalid
		}
	}

	user, err := s.userRepository.GetUserByIDWithoutPlan(stored.UserID)
	if err != nil {
		return nil, ErrRefreshInvalid
	}
	if !user.IsActiveUser() || user.SessionSignedOut(stored.SignedInAt.Truncate(time.Second)) {
		_ = sessionRefreshRepository.RevokeFamily(stored.FamilyID, now)
		return nil, ErrRefreshInvalid
	}

	return s.issueRefreshToken(user, stored.FamilyID, stored.SignedInAt, stored.Claims, stored.FamilyExpiresAt)
}

// EndBrowserSession revokes the session the refresh token belongs to (sign-out).
// An unknown token is a no-op: there's nothing left to end.
func (s *UserService) EndBrowserSession(rawRefreshToken string) error {
	if rawRefreshToken == "" {
		return nil
	}
	stored, err := sessionRefreshRepository.GetByHash(hashRefreshToken(rawRefreshToken))
	if err != nil {
		return fmt.Errorf("failed to read the session: %w", err)
	}
	if stored == nil {
		return nil
	}
	if err := sessionRefreshRepository.RevokeFamily(stored.FamilyID, time.Now().UTC()); err != nil {
		return fmt.Errorf("failed to end the session: %w", err)
	}
	notifySessionRevocation(stored.UserID)
	return nil
}

// StartSessionCleanup deletes long-expired refresh tokens hourly across
// replicas (leader-locked).
func StartSessionCleanup(ctx context.Context) {
	const every = time.Hour
	go func() {
		ticker := time.NewTicker(every)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_, err := leaderlock.RunAtMostEvery(ctx, cache.GetCache(), "session-refresh-cleanup",
					every, 2*every, deleteExpiredRefreshTokens)
				if err != nil {
					logger.GetLogger().Warn("Browser session cleanup failed", "error", err)
				}
			}
		}
	}()
}

func (s *UserService) issueRefreshToken(
	user *users_models.User,
	familyID uuid.UUID,
	signedInAt time.Time,
	claims users_models.SessionClaims,
	familyExpiresAt time.Time,
) (*BrowserSession, error) {
	now := time.Now().UTC()
	raw, err := newRefreshToken()
	if err != nil {
		return nil, err
	}
	if err := sessionRefreshRepository.Create(&users_models.SessionRefreshToken{
		ID:              uuid.New(),
		FamilyID:        familyID,
		UserID:          user.ID,
		TokenHash:       hashRefreshToken(raw),
		SignedInAt:      signedInAt,
		Claims:          claims,
		FamilyExpiresAt: familyExpiresAt,
		CreatedAt:       now,
	}); err != nil {
		return nil, fmt.Errorf("failed to store the session: %w", err)
	}

	extra := map[string]any{}
	for name, value := range claims {
		extra[name] = value
	}
	extra[AuthTimeClaim] = signedInAt.Unix()
	ttl := min(BrowserAccessTokenTTL, familyExpiresAt.Sub(now))
	access, err := s.GenerateAccessTokenWithOptions(user, AccessTokenOptions{
		TTL: ttl, ExtraClaims: extra, NotASignIn: true,
	})
	if err != nil {
		return nil, err
	}

	return &BrowserSession{
		AccessToken:      access.Token,
		RefreshToken:     raw,
		RefreshExpiresAt: familyExpiresAt,
		UserID:           user.ID,
		Email:            user.Email,
	}, nil
}

func (s *UserService) endReusedFamily(stored *users_models.SessionRefreshToken, now time.Time) {
	if err := sessionRefreshRepository.RevokeFamily(stored.FamilyID, now); err != nil {
		logger.GetLogger().Error("Failed to end a session whose refresh token was reused", "error", err)
	}
	notifySessionRevocation(stored.UserID)
	logger.GetLogger().Warn("A browser session's refresh token was used twice; the session was ended",
		"user", stored.UserID)
	if s.auditLogWriter != nil {
		s.auditLogWriter.WriteAuditLog(
			"Session ended: its refresh token was used again after being replaced (it may have been copied)",
			&stored.UserID, nil,
		)
	}
}

func deleteExpiredRefreshTokens(context.Context) error {
	cutoff := time.Now().UTC().Add(-expiredRefreshKept)
	for {
		deleted, err := sessionRefreshRepository.DeleteExpired(cutoff, 5000)
		if err != nil || deleted < 5000 {
			return err
		}
	}
}

func newRefreshToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("failed to generate a refresh token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

func hashRefreshToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
