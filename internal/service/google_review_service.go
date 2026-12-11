package service

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"github.com/eandstravel/digitalservice/internal/repository"
	"github.com/eandstravel/digitalservice/pkg/secretbox"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.uber.org/zap"
)

const (
	googleStateTTL   = 10 * time.Minute
	googleSyncBudget = 2 * time.Minute
	googleStatusWait = 10 * time.Second
	googleMaxSyncPgs = 200
	googleStatePurp  = "google-oauth-state"

	googleErrReconnect = "reconnect required"
	googleErrSync      = "sync failed"
)

var (
	// ErrNotConnected means the tenant has no usable Google connection or location.
	ErrNotConnected = errors.New("google reviews: not connected")
	// ErrInvalidOAuthState is the one generic error for any bad, expired or
	// foreign OAuth state.
	ErrInvalidOAuthState = errors.New("google reviews: invalid state")
	// ErrLocationNotFound means the chosen location is not offered by the connected account.
	ErrLocationNotFound = errors.New("google reviews: location not found")
	// ErrReconnectRequired means Google rejected the stored grant; the owner must reconnect.
	ErrReconnectRequired = errors.New("google reviews: reconnect required")
	// ErrSyncFailed is the generic outcome of a failed sync (details stay out of errors).
	ErrSyncFailed = errors.New("google reviews: sync failed")
	// ErrSyncInProgress means a sync for this tenant is already running.
	ErrSyncInProgress = errors.New("google reviews: sync in progress")
)

// googleConnStore is the slice of GoogleConnectionRepo this service uses.
type googleConnStore interface {
	Get(ctx context.Context, tenantID primitive.ObjectID) (*models.GoogleConnection, error)
	Upsert(ctx context.Context, c *models.GoogleConnection) error
	SetStatus(ctx context.Context, tenantID primitive.ObjectID, ok bool, errMsg string, count int, needsReconnect bool) error
	Delete(ctx context.Context, tenantID primitive.ObjectID) error
}

// googleReviewStore is the slice of ReviewRepo this service uses.
type googleReviewStore interface {
	UpsertGoogle(ctx context.Context, tenantID primitive.ObjectID, rev *models.Review) (bool, error)
	MarkGoogleRemoved(ctx context.Context, tenantID primitive.ObjectID, keepIDs []string) (int64, error)
	FindWebsiteMatches(ctx context.Context, tenantID primitive.ObjectID, name string, star int) ([]*models.Review, error)
	LinkGoogleReview(ctx context.Context, tenantID, id primitive.ObjectID, googleReviewID string) error
	GoogleReviewStates(ctx context.Context, tenantID primitive.ObjectID) (map[string]repository.GoogleReviewState, error)
}

// GoogleStatus is the connection state shown to the owner. It never carries the token.
type GoogleStatus struct {
	Connected        bool       `json:"connected"`
	LocationSelected bool       `json:"location_selected"`
	AccountID        string     `json:"account_id,omitempty"`
	LocationID       string     `json:"location_id,omitempty"`
	LastSyncAt       *time.Time `json:"last_sync_at,omitempty"`
	LastSyncOK       bool       `json:"last_sync_ok"`
	LastError        string     `json:"last_error,omitempty"`
	LastSyncedCount  int        `json:"last_synced_count"`
	NeedsReconnect   bool       `json:"needs_reconnect"`
}

// SyncResult counts what one sync changed.
type SyncResult struct{ Imported, Updated, Linked, Removed int }

type GoogleReviewService struct {
	client  GoogleClient
	conns   googleConnStore
	reviews googleReviewStore
	box     *secretbox.Box
	log     *zap.Logger
	now     func() time.Time
	// running guards against overlapping syncs of one tenant. It is per-process:
	// the service assumes a single app instance. Running several instances needs
	// a database-level lock instead (writes are idempotent, so the cost of an
	// overlap is duplicate work and racing status writes).
	running sync.Map // tenant hex -> struct{}
	budget  time.Duration
}

func NewGoogleReviewService(client GoogleClient, conns googleConnStore, reviews googleReviewStore, box *secretbox.Box, log *zap.Logger) *GoogleReviewService {
	if log == nil {
		log = zap.NewNop()
	}
	return &GoogleReviewService{client: client, conns: conns, reviews: reviews, box: box, log: log, now: time.Now, budget: googleSyncBudget}
}

// ---- OAuth state ----

func (s *GoogleReviewService) statePayload(tenantID, userID primitive.ObjectID, exp time.Time) string {
	return tenantID.Hex() + "|" + userID.Hex() + "|" + strconv.FormatInt(exp.Unix(), 10)
}

func (s *GoogleReviewService) signState(payload string) string {
	mac := s.box.Sign(googleStatePurp, []byte(payload))
	return base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(mac)
}

// AuthURL returns the Google consent URL carrying a signed state bound to the
// tenant and user and valid for ten minutes.
func (s *GoogleReviewService) AuthURL(tenantID, userID primitive.ObjectID) (string, error) {
	state := s.signState(s.statePayload(tenantID, userID, s.now().Add(googleStateTTL)))
	return s.client.AuthURL(state), nil
}

func (s *GoogleReviewService) verifyState(tenantID, userID primitive.ObjectID, state string) bool {
	parts := strings.Split(state, ".")
	if len(parts) != 2 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	mac, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	if !hmac.Equal(mac, s.box.Sign(googleStatePurp, payload)) {
		return false
	}
	f := strings.Split(string(payload), "|")
	if len(f) != 3 {
		return false
	}
	exp, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil || !s.now().Before(time.Unix(exp, 0)) {
		return false
	}
	// Compare the bound identities in constant time as well.
	want := s.statePayload(tenantID, userID, time.Unix(exp, 0))
	return hmac.Equal([]byte(want), payload)
}

// ---- connect ----

// Callback finishes the OAuth flow: it verifies the state, exchanges the code,
// stores the encrypted refresh token and returns the locations to choose from.
func (s *GoogleReviewService) Callback(ctx context.Context, tenantID, userID primitive.ObjectID, code, state string) ([]GoogleLocation, error) {
	if !s.verifyState(tenantID, userID, state) {
		return nil, ErrInvalidOAuthState
	}
	refresh, err := s.client.Exchange(ctx, code)
	if err != nil {
		s.log.Warn("google code exchange failed", zap.String("tenant_id", tenantID.Hex()), zap.String("outcome", "exchange_failed"))
		return nil, errors.New("google reviews: connect failed")
	}
	sealed, err := s.box.Seal(refresh)
	if err != nil {
		return nil, errors.New("google reviews: connect failed")
	}
	access, err := s.client.AccessToken(ctx, refresh)
	if err != nil {
		s.log.Warn("google access token failed", zap.String("tenant_id", tenantID.Hex()), zap.String("outcome", "access_token_failed"))
		return nil, errors.New("google reviews: connect failed")
	}
	locs, err := s.client.ListLocations(ctx, access)
	if err != nil {
		s.log.Warn("google list locations failed", zap.String("tenant_id", tenantID.Hex()), zap.String("outcome", "list_locations_failed"))
		return nil, errors.New("google reviews: connect failed")
	}
	conn := &models.GoogleConnection{TenantID: tenantID, RefreshTokenEnc: sealed, ConnectedBy: &userID, ConnectedAt: s.now()}
	// A reconnect keeps the previously chosen location.
	if old, err := s.conns.Get(ctx, tenantID); err == nil {
		conn.AccountID, conn.LocationID, conn.PlaceID = old.AccountID, old.LocationID, old.PlaceID
	} else if !errors.Is(err, mongo.ErrNoDocuments) {
		return nil, errors.New("google reviews: connect failed")
	}
	if err := s.conns.Upsert(ctx, conn); err != nil {
		return nil, errors.New("google reviews: connect failed")
	}
	s.log.Info("google connected", zap.String("tenant_id", tenantID.Hex()), zap.String("outcome", "connected"))
	return locs, nil
}

func (s *GoogleReviewService) loadConn(ctx context.Context, tenantID primitive.ObjectID) (*models.GoogleConnection, error) {
	c, err := s.conns.Get(ctx, tenantID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrNotConnected
	}
	if err != nil {
		return nil, errors.New("google reviews: load connection failed")
	}
	if c.RefreshTokenEnc == "" {
		return nil, ErrNotConnected
	}
	return c, nil
}

// SelectLocation records the chosen location after checking that the connected
// Google account really offers it.
func (s *GoogleReviewService) SelectLocation(ctx context.Context, tenantID primitive.ObjectID, accountID, locationID string) error {
	c, err := s.loadConn(ctx, tenantID)
	if err != nil {
		return err
	}
	refresh, err := s.box.Open(c.RefreshTokenEnc)
	if err != nil {
		return ErrReconnectRequired
	}
	access, err := s.client.AccessToken(ctx, refresh)
	if err != nil {
		if errors.Is(err, ErrGoogleInvalidGrant) {
			return ErrReconnectRequired
		}
		return errors.New("google reviews: location lookup failed")
	}
	locs, err := s.client.ListLocations(ctx, access)
	if err != nil {
		return errors.New("google reviews: location lookup failed")
	}
	for _, l := range locs {
		if l.AccountID == accountID && l.LocationID == locationID {
			c.AccountID, c.LocationID = l.AccountID, l.LocationID
			// A location without a place id must not wipe one already stored.
			if l.PlaceID != "" {
				c.PlaceID = l.PlaceID
			}
			if err := s.conns.Upsert(ctx, c); err != nil {
				return errors.New("google reviews: save location failed")
			}
			return nil
		}
	}
	return ErrLocationNotFound
}

// Status reports the connection state; no connection is not an error.
func (s *GoogleReviewService) Status(ctx context.Context, tenantID primitive.ObjectID) (*GoogleStatus, error) {
	c, err := s.conns.Get(ctx, tenantID)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return &GoogleStatus{}, nil
	}
	if err != nil {
		return nil, errors.New("google reviews: load connection failed")
	}
	return &GoogleStatus{
		Connected: c.RefreshTokenEnc != "", LocationSelected: c.LocationID != "",
		AccountID: c.AccountID, LocationID: c.LocationID,
		LastSyncAt: c.LastSyncAt, LastSyncOK: c.LastSyncOK, LastError: c.LastError,
		LastSyncedCount: c.LastSyncedCount, NeedsReconnect: c.NeedsReconnect,
	}, nil
}

// Disconnect deletes the connection. Imported reviews are kept untouched.
func (s *GoogleReviewService) Disconnect(ctx context.Context, tenantID primitive.ObjectID) error {
	if err := s.conns.Delete(ctx, tenantID); err != nil {
		return errors.New("google reviews: disconnect failed")
	}
	s.log.Info("google disconnected", zap.String("tenant_id", tenantID.Hex()), zap.String("outcome", "disconnected"))
	return nil
}

// WriteReviewURL is the public link customers use to review the business.
// placeID is the tenant's id from tenantcore; when empty, the place id found
// through the selected Business Profile location is the fallback.
func (s *GoogleReviewService) WriteReviewURL(ctx context.Context, tenantID primitive.ObjectID, placeID string) (string, error) {
	id := strings.TrimSpace(placeID)
	if id == "" {
		c, err := s.conns.Get(ctx, tenantID)
		if errors.Is(err, mongo.ErrNoDocuments) {
			return "", ErrNotConnected
		}
		if err != nil {
			return "", errors.New("google reviews: load connection failed")
		}
		id = c.PlaceID
	}
	if id == "" {
		return "", ErrNotConnected
	}
	return "https://search.google.com/local/writereview?placeid=" + url.QueryEscape(id), nil
}

// ---- sync ----

// SyncTenant fetches every review page first; only a complete fetch is written,
// then absent reviews are flagged removed and the status recorded. Any failure
// before that point leaves the stored reviews untouched.
func (s *GoogleReviewService) SyncTenant(ctx context.Context, tenantID primitive.ObjectID) (SyncResult, error) {
	var res SyncResult
	key := tenantID.Hex()
	if _, busy := s.running.LoadOrStore(key, struct{}{}); busy {
		return res, ErrSyncInProgress
	}
	defer s.running.Delete(key)

	ctx, cancel := context.WithTimeout(ctx, s.budget)
	defer cancel()

	conn, err := s.loadConn(ctx, tenantID)
	if err != nil {
		return res, err
	}
	if conn.NeedsReconnect {
		return res, ErrReconnectRequired
	}
	if conn.LocationID == "" {
		return res, ErrNotConnected
	}
	log := s.log.With(zap.String("tenant_id", key))

	refresh, err := s.box.Open(conn.RefreshTokenEnc)
	if err != nil {
		return res, s.fail(ctx, log, conn, ErrGoogleInvalidGrant)
	}
	access, err := s.client.AccessToken(ctx, refresh)
	if err != nil {
		return res, s.fail(ctx, log, conn, err)
	}

	var fetched []GoogleReview
	page := ""
	for i := 0; ; i++ {
		if i >= googleMaxSyncPgs {
			return res, s.fail(ctx, log, conn, errors.New("too many pages"))
		}
		revs, next, err := s.client.ListReviews(ctx, access, conn.AccountID, conn.LocationID, page)
		if err != nil {
			return res, s.fail(ctx, log, conn, err)
		}
		fetched = append(fetched, revs...)
		if next == "" {
			break
		}
		page = next
	}

	states, err := s.reviews.GoogleReviewStates(ctx, tenantID)
	if err != nil {
		return res, s.fail(ctx, log, conn, err)
	}
	keep := make([]string, 0, len(fetched))
	for _, g := range fetched {
		keep = append(keep, g.Name)
		st, seen := states[g.Name]
		if seen && st.Linked {
			continue
		}
		mapped, err := MapGoogleReview(g)
		if err != nil {
			continue // unmappable rating: leave the row as it is, still counted as present
		}
		if seen && !st.Removed && st.UpdateTime != nil && mapped.GoogleUpdateTime != nil && st.UpdateTime.Equal(*mapped.GoogleUpdateTime) {
			continue
		}
		if !seen {
			cands, err := s.reviews.FindWebsiteMatches(ctx, tenantID, mapped.RelatedCustomer, mapped.Star)
			if err != nil {
				return res, s.fail(ctx, log, conn, err)
			}
			if m := MatchWebsiteReview(mapped, cands); m != nil {
				if err := s.reviews.LinkGoogleReview(ctx, tenantID, m.ID, g.Name); err != nil {
					return res, s.fail(ctx, log, conn, err)
				}
				res.Linked++
				continue
			}
		}
		inserted, err := s.reviews.UpsertGoogle(ctx, tenantID, mapped)
		if err != nil {
			return res, s.fail(ctx, log, conn, err)
		}
		if inserted {
			res.Imported++
		} else {
			res.Updated++
		}
	}
	// An empty list while reviews are stored is treated as a transient glitch:
	// removing everything on it would hide the whole storefront list.
	if len(fetched) > 0 || len(states) == 0 {
		removed, err := s.reviews.MarkGoogleRemoved(ctx, tenantID, keep)
		if err != nil {
			return res, s.fail(ctx, log, conn, err)
		}
		res.Removed = int(removed)
	}

	sctx, scancel := statusContext(ctx)
	defer scancel()
	if err := s.conns.SetStatus(sctx, tenantID, true, "", len(fetched), false); err != nil {
		log.Error("google status save failed", zap.String("outcome", "status_save_failed"))
		return res, ErrSyncFailed
	}
	log.Info("google sync done", zap.String("outcome", "ok"),
		zap.Int("imported", res.Imported), zap.Int("updated", res.Updated), zap.Int("linked", res.Linked), zap.Int("removed", res.Removed))
	return res, nil
}

// fail records a fixed, non-sensitive status and returns a generic error. The
// upstream error is inspected for invalid_grant only and never logged or returned.
func (s *GoogleReviewService) fail(ctx context.Context, log *zap.Logger, conn *models.GoogleConnection, cause error) error {
	msg, reconnect, ret := googleErrSync, false, ErrSyncFailed
	if errors.Is(cause, ErrGoogleInvalidGrant) {
		msg, reconnect, ret = googleErrReconnect, true, ErrReconnectRequired
	}
	sctx, cancel := statusContext(ctx)
	defer cancel()
	if err := s.conns.SetStatus(sctx, conn.TenantID, false, msg, conn.LastSyncedCount, reconnect); err != nil {
		log.Error("google status save failed", zap.String("outcome", "status_save_failed"))
	}
	log.Warn("google sync failed", zap.String("outcome", strings.ReplaceAll(msg, " ", "_")))
	return ret
}

// statusContext outlives a cancelled or timed-out sync so the outcome is still recorded.
func statusContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), googleStatusWait)
}
