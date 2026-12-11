package private

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/eandstravel/digitalservice/internal/api/apictx"
	"github.com/eandstravel/digitalservice/internal/service"
	"github.com/eandstravel/digitalservice/pkg/apierr"
	"github.com/eandstravel/digitalservice/pkg/httpx"
	"github.com/eandstravel/digitalservice/pkg/response"
	"github.com/gin-gonic/gin"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Bounds on client-supplied OAuth fields; real values are far shorter.
const (
	maxOAuthCodeLen  = 2048
	maxOAuthStateLen = 1024
	maxGoogleIDLen   = 256
)

// googleReviewsService is the service surface this controller uses; a local
// interface so handler tests can fake it.
type googleReviewsService interface {
	AuthURL(tenantID, userID primitive.ObjectID) (string, error)
	Callback(ctx context.Context, tenantID, userID primitive.ObjectID, code, state string) ([]service.GoogleLocation, error)
	SelectLocation(ctx context.Context, tenantID primitive.ObjectID, accountID, locationID string) error
	Status(ctx context.Context, tenantID primitive.ObjectID) (*service.GoogleStatus, error)
	SyncTenant(ctx context.Context, tenantID primitive.ObjectID) (service.SyncResult, error)
	Disconnect(ctx context.Context, tenantID primitive.ObjectID) error
}

// googleReviewsController serves the admin's Google reviews integration. A nil
// svc means the feature is off: every handler answers 404.
type googleReviewsController struct {
	svc googleReviewsService
}

// registerGoogleReviews mounts the integration on the admin group (Auth("admin")
// and the subscription gate apply). The routes exist even when the feature is
// off so authentication is checked first; the handlers then answer 404.
func registerGoogleReviews(admin *httpx.G, h *googleReviewsController, syncLimit gin.HandlerFunc) {
	g := admin.Group("/integrations/google")
	g.GET("", h.Status)
	g.GET("/auth-url", h.AuthURL)
	g.POST("/callback", h.Callback)
	g.PUT("/location", h.SelectLocation)
	if syncLimit != nil {
		g.Group("", syncLimit).POST("/sync", h.Sync)
	} else {
		g.POST("/sync", h.Sync)
	}
	g.DELETE("", h.Disconnect)
}

func (h *googleReviewsController) off() bool { return h.svc == nil }

// googleErr maps service outcomes to generic client errors. Upstream text never
// reaches the client.
func googleErr(err error) error {
	switch {
	case errors.Is(err, service.ErrInvalidOAuthState):
		return apierr.BadRequest("invalid or expired request")
	case errors.Is(err, service.ErrLocationNotFound):
		return apierr.NotFound("location")
	case errors.Is(err, service.ErrNotConnected):
		return apierr.Conflict("google is not connected")
	case errors.Is(err, service.ErrReconnectRequired):
		return apierr.Conflict("google must be reconnected")
	case errors.Is(err, service.ErrSyncInProgress):
		return apierr.Conflict("a sync is already running")
	case errors.Is(err, service.ErrSyncFailed):
		return apierr.Upstream(apierr.DomainGeneral, err)
	default:
		return apierr.Internal(err)
	}
}

func (h *googleReviewsController) Status(c *gin.Context) error {
	if h.off() {
		return apierr.NotFound("resource")
	}
	st, err := h.svc.Status(c.Request.Context(), apictx.TenantID(c))
	if err != nil {
		return googleErr(err)
	}
	response.OK(c, st)
	return nil
}

func (h *googleReviewsController) AuthURL(c *gin.Context) error {
	if h.off() {
		return apierr.NotFound("resource")
	}
	uid := apictx.ActorID(c)
	if uid == nil {
		return apierr.Unauthorized("")
	}
	u, err := h.svc.AuthURL(apictx.TenantID(c), *uid)
	if err != nil {
		return googleErr(err)
	}
	response.OK(c, gin.H{"url": u})
	return nil
}

type googleCallbackRequest struct {
	Code  string `json:"code"`
	State string `json:"state"`
}

func (h *googleReviewsController) Callback(c *gin.Context) error {
	if h.off() {
		return apierr.NotFound("resource")
	}
	var req googleCallbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return apierr.BadRequest("invalid request")
	}
	if req.Code == "" || req.State == "" || len(req.Code) > maxOAuthCodeLen || len(req.State) > maxOAuthStateLen {
		return apierr.BadRequest("invalid or expired request")
	}
	uid := apictx.ActorID(c)
	if uid == nil {
		return apierr.Unauthorized("")
	}
	locs, err := h.svc.Callback(c.Request.Context(), apictx.TenantID(c), *uid, req.Code, req.State)
	if err != nil {
		return googleErr(err)
	}
	out := make([]gin.H, 0, len(locs))
	for _, l := range locs {
		out = append(out, gin.H{"account_id": l.AccountID, "location_id": l.LocationID, "title": l.Title, "place_id": l.PlaceID})
	}
	response.OK(c, gin.H{"locations": out})
	return nil
}

type googleLocationRequest struct {
	AccountID  string `json:"account_id"`
	LocationID string `json:"location_id"`
}

func (h *googleReviewsController) SelectLocation(c *gin.Context) error {
	if h.off() {
		return apierr.NotFound("resource")
	}
	var req googleLocationRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		return apierr.BadRequest("invalid request")
	}
	if req.AccountID == "" || req.LocationID == "" || len(req.AccountID) > maxGoogleIDLen || len(req.LocationID) > maxGoogleIDLen {
		return apierr.ValidationFailed("account_id and location_id are required")
	}
	if err := h.svc.SelectLocation(c.Request.Context(), apictx.TenantID(c), req.AccountID, req.LocationID); err != nil {
		return googleErr(err)
	}
	response.OK(c, gin.H{"updated": true})
	return nil
}

// googleSyncWriteDeadline sits just above the service's 2 minute sync budget.
// The server-wide WriteTimeout (15 s) would otherwise cut the response off.
const googleSyncWriteDeadline = 2*time.Minute + 30*time.Second

// extendSyncWriteDeadline lifts the write deadline for this request only. A
// writer without deadline support (tests) returns ErrNotSupported, ignored.
func extendSyncWriteDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(googleSyncWriteDeadline))
}

func (h *googleReviewsController) Sync(c *gin.Context) error {
	if h.off() {
		return apierr.NotFound("resource")
	}
	extendSyncWriteDeadline(c.Writer)
	res, err := h.svc.SyncTenant(c.Request.Context(), apictx.TenantID(c))
	if err != nil {
		return googleErr(err)
	}
	response.OK(c, gin.H{"imported": res.Imported, "updated": res.Updated, "linked": res.Linked, "removed": res.Removed})
	return nil
}

func (h *googleReviewsController) Disconnect(c *gin.Context) error {
	if h.off() {
		return apierr.NotFound("resource")
	}
	if err := h.svc.Disconnect(c.Request.Context(), apictx.TenantID(c)); err != nil {
		return googleErr(err)
	}
	response.OK(c, gin.H{"disconnected": true})
	return nil
}

type hiddenRequest struct {
	Hidden *bool `json:"hidden"`
}

// SetReviewHidden is the only route that may change a review's hidden flag.
func (h *contentController) SetReviewHidden(c *gin.Context) error {
	var req hiddenRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Hidden == nil {
		return apierr.BadRequest("hidden (true or false) is required")
	}
	if err := h.review.SetHidden(c.Request.Context(), apictx.TenantID(c), c.Param("id"), *req.Hidden, apictx.ActorID(c)); err != nil {
		return err
	}
	response.OK(c, gin.H{"hidden": *req.Hidden})
	return nil
}

// googlePlaceService stores the tenant's Google place id.
type googlePlaceService interface {
	PlaceID(ctx context.Context, tenantID primitive.ObjectID) (string, error)
	SetPlaceID(ctx context.Context, tenantID primitive.ObjectID, placeID string) error
}

// googlePlaceController serves the place id setting. Unlike the OAuth routes
// it works whether or not Google reviews sync is configured.
type googlePlaceController struct {
	svc googlePlaceService
}

func registerGooglePlace(admin *httpx.G, h *googlePlaceController) {
	g := admin.Group("/integrations/google/place")
	g.GET("", h.Get)
	g.PUT("", h.Put)
}

func (h *googlePlaceController) Get(c *gin.Context) error {
	if h.svc == nil {
		return apierr.NotFound("resource")
	}
	id, err := h.svc.PlaceID(c.Request.Context(), apictx.TenantID(c))
	if err != nil {
		return apierr.Internal(err)
	}
	response.OK(c, gin.H{"place_id": id})
	return nil
}

type googlePlaceRequest struct {
	PlaceID *string `json:"place_id"`
}

func (h *googlePlaceController) Put(c *gin.Context) error {
	if h.svc == nil {
		return apierr.NotFound("resource")
	}
	var req googlePlaceRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.PlaceID == nil {
		return apierr.BadRequest("invalid request")
	}
	if err := h.svc.SetPlaceID(c.Request.Context(), apictx.TenantID(c), *req.PlaceID); err != nil {
		if errors.Is(err, service.ErrInvalidPlaceID) {
			return apierr.ValidationFailed("place_id is not a valid Google place id")
		}
		return apierr.Internal(err)
	}
	id := strings.TrimSpace(*req.PlaceID)
	response.OK(c, gin.H{"place_id": id})
	return nil
}
