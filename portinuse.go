package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/NassB/dualnet/internal/procinfo"
)

// portError means that one of dualnet's two addresses cannot be opened, usually
// because another program (an SSH tunnel, another proxy, a local web server)
// already uses its port.
type portError struct {
	addr  string
	ui    bool   // the interface's address, otherwise the proxy's
	owner string // the program using the port ("" = not known)
	err   error
}

func (e *portError) Error() string { return e.message(false) }
func (e *portError) Unwrap() error { return e.err }

// message says what happened and what to do, in French or in English.
func (e *portError) message(french bool) string {
	what := "proxy"
	if e.ui {
		what = "interface"
	}
	switch {
	case french && e.owner != "":
		return fmt.Sprintf("dualnet ne peut pas démarrer : l'adresse de son %s, %s, est déjà utilisée par %s.\n\nFermez ce programme, puis relancez dualnet.", what, e.addr, e.owner)
	case french:
		return fmt.Sprintf("dualnet ne peut pas démarrer : l'adresse de son %s, %s, n'est pas disponible. Un autre programme l'utilise sans doute.\n\nFermez ce programme, puis relancez dualnet.\n\n(%v)", what, e.addr, e.err)
	case e.owner != "":
		return fmt.Sprintf("dualnet cannot start: the address of its %s, %s, is already used by %s.\n\nClose that program, then start dualnet again.", what, e.addr, e.owner)
	}
	return fmt.Sprintf("dualnet cannot start: the address of its %s, %s, is not available. Another program is probably using it.\n\nClose that program, then start dualnet again.\n\n(%v)", what, e.addr, e.err)
}

// listenPort opens the address of the interface (ui) or of the proxy; its error
// is a *portError.
func listenPort(addr string, ui bool) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil {
		return ln, nil
	}
	e := &portError{addr: addr, ui: ui, err: err}
	if a, err := net.ResolveTCPAddr("tcp", addr); err == nil {
		ap := a.AddrPort()
		e.owner = procinfo.Listener(ap.Addr(), ap.Port())
	}
	return nil, e
}

// alreadyRunning reports whether starting failed because another dualnet runs:
// the interface's address is taken, and it is dualnet's page that answers there.
func alreadyRunning(err error) bool {
	var e *portError
	if !errors.As(err, &e) || !e.ui {
		return false
	}
	c := http.Client{
		Timeout:       10 * time.Second,                         // a dualnet that is still starting answers late
		Transport:     &http.Transport{DisableKeepAlives: true}, // no proxy: this address is on this PC
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := c.Get("http://" + e.addr + "/")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return bytes.Contains(head, []byte("<title>dualnet</title>")) // the same in every version
}
