package ui

import (
	"net/http"
	"strconv"
)

// stickyMinutes is how long a site stays on the same link now (0 = every
// connection is spread).
func (s *Server) stickyMinutes() float64 {
	if s.Sticky == nil {
		return 0
	}
	return s.Sticky().Minutes()
}

// setSticky sets how long a site stays on the same link: ?minutes=<0-1440>
// (0 = spread every connection). It applies to the next connections.
func (s *Server) setSticky(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.URL.Query().Get("minutes"))
	if err != nil || n < 0 || n > 24*60 || s.Store == nil {
		http.Error(w, "invalid value", http.StatusBadRequest)
		return
	}
	s.Store.SetStickyMinutes(n)
	w.WriteHeader(http.StatusNoContent)
}
