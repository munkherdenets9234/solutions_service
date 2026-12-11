package private

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type deadlineWriter struct {
	http.ResponseWriter
	writeDeadline time.Time
}

func (d *deadlineWriter) SetWriteDeadline(t time.Time) error {
	d.writeDeadline = t
	return nil
}

func TestExtendSyncWriteDeadline(t *testing.T) {
	w := &deadlineWriter{ResponseWriter: httptest.NewRecorder()}
	before := time.Now()
	extendSyncWriteDeadline(w)
	// Must outlast the 2 minute sync budget but stay bounded.
	if d := w.writeDeadline.Sub(before); d < 2*time.Minute+10*time.Second || d > 3*time.Minute {
		t.Fatalf("deadline offset = %v", d)
	}
	// A writer without deadline support (httptest recorder) must not panic.
	extendSyncWriteDeadline(httptest.NewRecorder())
}
