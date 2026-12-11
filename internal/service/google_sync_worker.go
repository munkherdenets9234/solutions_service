package service

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.uber.org/zap"
)

const (
	googleSyncConcurrency = 3
	// googleTenantTimeout bounds one tenant's sync; it sits above the service's
	// own sync budget so the service's cleaner timeout normally fires first.
	googleTenantTimeout = 3 * time.Minute
	googleListTimeout   = 30 * time.Second
	// googleFirstRunMaxJitter spreads restarts so a fleet does not hit Google together.
	googleFirstRunMaxJitter = time.Minute
)

type (
	googleSyncer interface {
		SyncTenant(ctx context.Context, tenantID primitive.ObjectID) (SyncResult, error)
	}
	connectionLister interface {
		ListConnected(ctx context.Context) ([]*models.GoogleConnection, error)
	}
)

// GoogleSyncWorker syncs every connected tenant's Google reviews on an interval.
type GoogleSyncWorker struct {
	svc           googleSyncer
	conns         connectionLister
	interval      time.Duration
	log           *zap.Logger
	firstDelay    func() time.Duration
	tenantTimeout time.Duration
}

func NewGoogleSyncWorker(svc googleSyncer, conns connectionLister, interval time.Duration, log *zap.Logger) *GoogleSyncWorker {
	if log == nil {
		log = zap.NewNop()
	}
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	return &GoogleSyncWorker{
		svc: svc, conns: conns, interval: interval, log: log,
		firstDelay:    func() time.Duration { return defaultFirstDelay(interval) },
		tenantTimeout: googleTenantTimeout,
	}
}

// defaultFirstDelay is a random wait up to a minute (and never more than the interval).
func defaultFirstDelay(interval time.Duration) time.Duration {
	max := googleFirstRunMaxJitter
	if interval < max {
		max = interval
	}
	return time.Duration(rand.Int63n(int64(max) + 1))
}

// Run waits a jittered delay, then syncs every interval until ctx is done.
func (w *GoogleSyncWorker) Run(ctx context.Context) {
	if w == nil || w.svc == nil || w.conns == nil {
		return
	}
	if !sleepCtx(ctx, w.firstDelay()) {
		return
	}
	for {
		w.runOnce(ctx)
		if !sleepCtx(ctx, w.interval) {
			return
		}
	}
}

// sleepCtx waits d; it reports false when ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// runOnce syncs all connected tenants, three at a time. One tenant's failure
// never affects another.
func (w *GoogleSyncWorker) runOnce(ctx context.Context) {
	listCtx, cancel := context.WithTimeout(ctx, googleListTimeout)
	conns, err := w.conns.ListConnected(listCtx)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			w.log.Error("google sync: listing connections failed", zap.String("outcome", "list_failed"))
		}
		return
	}
	sem := make(chan struct{}, googleSyncConcurrency)
	var wg sync.WaitGroup
loop:
	for _, c := range conns {
		if c == nil {
			continue
		}
		select {
		case <-ctx.Done():
			break loop
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(id primitive.ObjectID) {
			defer wg.Done()
			defer func() { <-sem }()
			w.syncOne(ctx, id)
		}(c.TenantID)
	}
	wg.Wait()
}

func (w *GoogleSyncWorker) syncOne(ctx context.Context, id primitive.ObjectID) {
	tlog := w.log.With(zap.String("tenant_id", id.Hex()))
	defer func() {
		if recover() != nil {
			tlog.Error("google sync panicked", zap.String("outcome", "panic"))
		}
	}()
	tctx, cancel := context.WithTimeout(ctx, w.tenantTimeout)
	defer cancel()
	res, err := w.svc.SyncTenant(tctx, id)
	switch {
	case err == nil:
		tlog.Info("google sync done", zap.String("outcome", "ok"),
			zap.Int("imported", res.Imported), zap.Int("updated", res.Updated),
			zap.Int("linked", res.Linked), zap.Int("removed", res.Removed))
	case errors.Is(err, ErrReconnectRequired):
		tlog.Debug("google sync skipped", zap.String("outcome", "reconnect_required"))
	case errors.Is(err, ErrNotConnected):
		tlog.Debug("google sync skipped", zap.String("outcome", "not_connected"))
	case errors.Is(err, ErrSyncInProgress):
		tlog.Info("google sync skipped", zap.String("outcome", "in_progress"))
	case ctx.Err() != nil:
		tlog.Info("google sync interrupted by shutdown", zap.String("outcome", "shutdown"))
	default:
		tlog.Warn("google sync failed", zap.String("outcome", "sync_failed"))
	}
}
