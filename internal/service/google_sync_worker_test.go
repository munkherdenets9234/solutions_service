package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eandstravel/digitalservice/internal/models"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

type fakeSyncer struct {
	mu      sync.Mutex
	calls   map[primitive.ObjectID]int
	errs    map[primitive.ObjectID]error
	active  int32
	maxSeen int32
	hold    time.Duration
	block   bool
}

func newFakeSyncer() *fakeSyncer {
	return &fakeSyncer{calls: map[primitive.ObjectID]int{}, errs: map[primitive.ObjectID]error{}}
}

func (f *fakeSyncer) SyncTenant(ctx context.Context, id primitive.ObjectID) (SyncResult, error) {
	n := atomic.AddInt32(&f.active, 1)
	defer atomic.AddInt32(&f.active, -1)
	for {
		m := atomic.LoadInt32(&f.maxSeen)
		if n <= m || atomic.CompareAndSwapInt32(&f.maxSeen, m, n) {
			break
		}
	}
	f.mu.Lock()
	f.calls[id]++
	err := f.errs[id]
	f.mu.Unlock()
	if f.block {
		<-ctx.Done()
		return SyncResult{}, ctx.Err()
	}
	if f.hold > 0 {
		select {
		case <-time.After(f.hold):
		case <-ctx.Done():
		}
	}
	return SyncResult{}, err
}

func (f *fakeSyncer) count(id primitive.ObjectID) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[id]
}

type fakeLister struct{ ids []primitive.ObjectID }

func (l fakeLister) ListConnected(ctx context.Context) ([]*models.GoogleConnection, error) {
	out := make([]*models.GoogleConnection, 0, len(l.ids))
	for _, id := range l.ids {
		out = append(out, &models.GoogleConnection{TenantID: id})
	}
	return out, nil
}

func newTenantIDs(n int) []primitive.ObjectID {
	out := make([]primitive.ObjectID, n)
	for i := range out {
		out[i] = primitive.NewObjectID()
	}
	return out
}

func newTestWorker(s googleSyncer, l connectionLister, interval time.Duration) *GoogleSyncWorker {
	w := NewGoogleSyncWorker(s, l, interval, nil)
	w.firstDelay = func() time.Duration { return 0 }
	return w
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met in time")
}

func TestGoogleSyncWorker_SyncsEveryTenantEachTick(t *testing.T) {
	tenants := newTenantIDs(4)
	s := newFakeSyncer()
	w := newTestWorker(s, fakeLister{tenants}, 20*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	waitFor(t, func() bool {
		for _, id := range tenants {
			if s.count(id) < 2 {
				return false
			}
		}
		return true
	})
	cancel()
	<-done
}

func TestGoogleSyncWorker_OneErrorDoesNotStopOthers(t *testing.T) {
	tenants := newTenantIDs(4)
	s := newFakeSyncer()
	s.errs[tenants[0]] = errors.New("boom")
	s.errs[tenants[1]] = ErrReconnectRequired
	s.errs[tenants[2]] = ErrNotConnected
	w := newTestWorker(s, fakeLister{tenants}, time.Hour)
	w.runOnce(context.Background())
	for _, id := range tenants {
		if s.count(id) != 1 {
			t.Fatalf("tenant %s synced %d times, want 1", id.Hex(), s.count(id))
		}
	}
}

func TestGoogleSyncWorker_ConcurrencyBounded(t *testing.T) {
	s := newFakeSyncer()
	s.hold = 20 * time.Millisecond
	w := newTestWorker(s, fakeLister{newTenantIDs(10)}, time.Hour)
	w.runOnce(context.Background())
	if m := atomic.LoadInt32(&s.maxSeen); m > 3 || m < 2 {
		t.Fatalf("max concurrency %d, want 2..3", m)
	}
}

func TestGoogleSyncWorker_ReturnsPromptlyOnCancel(t *testing.T) {
	s := newFakeSyncer()
	s.block = true
	w := newTestWorker(s, fakeLister{newTenantIDs(8)}, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	waitFor(t, func() bool { return atomic.LoadInt32(&s.active) > 0 })
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestGoogleSyncWorker_CancelDuringFirstDelay(t *testing.T) {
	s := newFakeSyncer()
	w := NewGoogleSyncWorker(s, fakeLister{newTenantIDs(1)}, time.Hour, nil)
	w.firstDelay = func() time.Duration { return time.Hour }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return during the first delay")
	}
}

func TestGoogleSyncWorker_PerTenantTimeout(t *testing.T) {
	s := newFakeSyncer()
	s.block = true
	w := newTestWorker(s, fakeLister{newTenantIDs(1)}, time.Hour)
	w.tenantTimeout = 30 * time.Millisecond
	done := make(chan struct{})
	go func() { w.runOnce(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("per-tenant timeout was not applied")
	}
}

func TestGoogleSyncWorker_NilSafe(t *testing.T) {
	var w *GoogleSyncWorker
	w.Run(context.Background())
}

func TestGoogleSyncWorker_JitterWithinBounds(t *testing.T) {
	for i := 0; i < 50; i++ {
		d := defaultFirstDelay(6 * time.Hour)
		if d < 0 || d > googleFirstRunMaxJitter {
			t.Fatalf("jitter %v out of bounds", d)
		}
	}
}
