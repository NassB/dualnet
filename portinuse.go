package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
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
	both  bool   // the interface and the proxy were given this same address
	err   error
}

// busy reports whether the port may be held by another program, rather than the
// address being wrong or missing on this PC.
func (e *portError) busy() bool {
	return errors.Is(e.err, syscall.EADDRINUSE) ||
		errors.Is(e.err, syscall.Errno(10048)) || // Windows: WSAEADDRINUSE
		errors.Is(e.err, syscall.Errno(10013)) // Windows: WSAEACCES, held for exclusive use or reserved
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
	case e.both: // only possible with the command line's options, which are in English
		return fmt.Sprintf("dualnet cannot start: its interface and its proxy cannot both use %s. Give -listen and -proxy different addresses.", e.addr)
	case e.owner == "" && !e.busy() && french:
		return fmt.Sprintf("dualnet ne peut pas démarrer : %v", e.err)
	case e.owner == "" && !e.busy():
		return fmt.Sprintf("dualnet cannot start: %v", e.err)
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
	if a, err := net.ResolveTCPAddr("tcp", addr); err == nil && e.busy() {
		ap := a.AddrPort()
		e.owner = procinfo.Listener(ap.Addr(), ap.Port())
	}
	return nil, e
}

// listenBoth opens the addresses of the interface and of the proxy ("" = no
// proxy, nil listener), or none of them.
func listenBoth(uiAddr, proxyAddr string) (uiLn, proxyLn net.Listener, err error) {
	if uiLn, err = listenPort(uiAddr, true); err != nil || proxyAddr == "" {
		return uiLn, nil, err
	}
	if proxyLn, err = listenPort(proxyAddr, false); err == nil {
		return uiLn, proxyLn, nil
	}
	uiLn.Close()
	// Free now that the interface let go of the same port? Then it was in the way.
	_, uiPort, _ := net.SplitHostPort(uiAddr)
	if _, port, _ := net.SplitHostPort(proxyAddr); port == uiPort {
		if ln, e := net.Listen("tcp", proxyAddr); e == nil {
			ln.Close()
			err = &portError{addr: proxyAddr, both: true, err: err}
		}
	}
	return nil, nil, err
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
	_, title, _ := bytes.Cut(head, []byte("<title>"))
	return bytes.HasPrefix(title, []byte("dualnet</title>")) // the same in every version
}
