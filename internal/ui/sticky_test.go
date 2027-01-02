package ui

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NassB/dualnet/internal/links"
	"github.com/NassB/dualnet/internal/store"
)

// The start value (-sticky) is used until a choice is made in Settings; the
// choice, 0 included, then wins and survives a restart.
func TestSetSticky(t *testing.T) {
	dir := t.TempDir()
	st := store.Open(dir)
	sticky := func() time.Duration { return st.Sticky(45 * time.Minute) }
	srv := &Server{Store: st, Sticky: sticky, Pool: links.PoolOf()}
	h := srv.Handler()
	post := func(minutes string) int {
		r := httptest.NewRequest("POST", "http://127.0.0.1/api/sticky?minutes="+minutes, nil)
		r.Header.Set("X-Dualnet", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if got := srv.stickyMinutes(); got != 45 {
		t.Fatalf("before any choice: %v min, want 45", got)
	}
	for _, bad := range []string{"", "-1", "1441", "1.5", "x"} {
		if c := post(bad); c != http.StatusBadRequest {
			t.Errorf("minutes=%q: HTTP %d, want 400", bad, c)
		}
	}
	if got := srv.stickyMinutes(); got != 45 {
		t.Fatalf("a refused value changed the setting to %v min", got)
	}
	for _, c := range []struct {
		minutes string
		want    time.Duration
	}{{"30", 30 * time.Minute}, {"0", 0}} {
		if code := post(c.minutes); code != http.StatusNoContent {
			t.Fatalf("minutes=%s: HTTP %d", c.minutes, code)
		}
		if got := sticky(); got != c.want {
			t.Errorf("minutes=%s: %v, want %v", c.minutes, got, c.want)
		}
		if got := store.Open(dir).Sticky(time.Hour); got != c.want {
			t.Errorf("minutes=%s after a restart: %v, want %v", c.minutes, got, c.want)
		}
	}
}
