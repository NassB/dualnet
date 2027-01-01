package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NassB/dualnet/internal/links"
	"github.com/NassB/dualnet/internal/ui"
)

func listenTest(t *testing.T, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// startFails starts dualnet on addresses that are not both free, and returns the
// error after checking that its message names the address and the program.
func startFails(t *testing.T, uiAddr, proxyAddr, taken string) *portError {
	t.Helper()
	t.Setenv("DUALNET_DATA", t.TempDir())
	app, err := startUI(context.Background(), uiConfig{listen: uiAddr, proxyAddr: proxyAddr, dir: t.TempDir()})
	var pe *portError
	if app != nil || !errors.As(err, &pe) {
		t.Fatalf("startUI = %v, %v; want a portError", app, err)
	}
	for _, msg := range []string{pe.message(false), pe.message(true)} {
		if !strings.Contains(msg, taken) {
			t.Errorf("the address is missing: %q", msg)
		}
		if exe, _ := os.Executable(); runtime.GOOS == "windows" && !strings.Contains(msg, filepath.Base(exe)) {
			t.Errorf("the program using the port is missing: %q", msg)
		}
	}
	return pe
}

// Another program uses the proxy's port: starting must fail with a message that
// says so, not stop later without a word, and must let go of the interface's
// address so that a second try can work.
func TestProxyPortInUse(t *testing.T) {
	other := listenTest(t, "127.0.0.1:0")
	defer other.Close()
	free := listenTest(t, "127.0.0.1:0")
	uiAddr := free.Addr().String()
	free.Close()

	pe := startFails(t, uiAddr, other.Addr().String(), other.Addr().String())
	if pe.ui || alreadyRunning(pe) {
		t.Error("a busy proxy port must not be taken for a running dualnet")
	}
	listenTest(t, uiAddr).Close()
}

// The interface and the proxy are given the same address: no program is to be
// closed, the options are to be changed.
func TestSameAddressTwice(t *testing.T) {
	t.Setenv("DUALNET_DATA", t.TempDir())
	free := listenTest(t, "127.0.0.1:0")
	addr := free.Addr().String()
	free.Close()
	_, err := startUI(context.Background(), uiConfig{listen: addr, proxyAddr: addr, dir: t.TempDir()})
	var pe *portError
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "-listen and -proxy") || strings.Contains(err.Error(), "Close that program") {
		t.Errorf("startUI: %v", err)
	}
	listenTest(t, addr).Close()
}

// The interface's port is taken: only a dualnet that answers there means
// "already running"; any other program is named in the message.
func TestInterfacePortInUse(t *testing.T) {
	t.Setenv("DUALNET_DATA", t.TempDir())
	running := httptest.NewServer((&ui.Server{Pool: links.PoolOf()}).Handler())
	defer running.Close()
	starting := listenTest(t, "127.0.0.1:0") // its address is open, but it does not answer yet
	defer starting.Close()
	time.AfterFunc(time.Second, func() { http.Serve(starting, (&ui.Server{Pool: links.PoolOf()}).Handler()) })
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("<html><title>Another server</title>not <title>dualnet</title></html>"))
	}))
	defer web.Close()
	toDualnet := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", running.URL)
		w.WriteHeader(http.StatusFound)
		w.Write([]byte("<title>dualnet</title>"))
	}))
	defer toDualnet.Close()
	raw := listenTest(t, "127.0.0.1:0") // not a web server
	defer raw.Close()
	go func() {
		for {
			c, err := raw.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	for _, c := range []struct {
		name, addr string
		want       bool
	}{
		{"a dualnet that is starting", starting.Addr().String(), true},
		{"dualnet", running.Listener.Addr().String(), true},
		{"a web server", web.Listener.Addr().String(), false},
		{"a redirection", toDualnet.Listener.Addr().String(), false},
		{"not a web server", raw.Addr().String(), false},
	} {
		pe := startFails(t, c.addr, "", c.addr)
		if got := alreadyRunning(pe); !pe.ui || got != c.want {
			t.Errorf("%s: ui %v, already running %v, want %v", c.name, pe.ui, got, c.want)
		}
	}
	if alreadyRunning(errors.New("bind: something else")) {
		t.Error("any other error is not a running dualnet")
	}
}

// A start that fails on a busy port has changed nothing: it must not undo
// anything either, as the Windows proxy may belong to a dualnet that runs.
func TestBusyPortUndoesNothing(t *testing.T) {
	if kind := os.Getenv("DUALNET_TEST_CHECK"); kind != "" {
		cleanup = func() { fmt.Println("undone") }
		err := errors.New("something else")
		if kind == "port" {
			err = &portError{addr: "127.0.0.1:1080", err: err}
		}
		check(err)
		return
	}
	for kind, want := range map[string]bool{"port": false, "other": true} {
		c := exec.Command(os.Args[0], "-test.run=^TestBusyPortUndoesNothing$")
		c.Env = append(os.Environ(), "DUALNET_TEST_CHECK="+kind, "APPDATA="+t.TempDir()) // no proxy backup there
		out, err := c.CombinedOutput()
		if got := strings.Contains(string(out), "undone"); got != want || err == nil {
			t.Errorf("%s error: undone %v, want %v (%v)\n%s", kind, got, want, err, out)
		}
	}
}

// An address this PC does not have: no other program is to blame.
func TestAddressNotAvailable(t *testing.T) {
	ln, err := listenPort("192.0.2.1:8090", false) // reserved for documentation
	if err == nil {
		ln.Close()
		t.Skip("this system opens addresses it does not have")
	}
	var pe *portError
	if !errors.As(err, &pe) {
		t.Fatalf("listenPort: %v, want a portError", err)
	}
	for _, msg := range []string{pe.message(false), pe.message(true)} {
		if !strings.Contains(msg, pe.err.Error()) || strings.Contains(msg, "program") {
			t.Errorf("message: %q", msg)
		}
	}
}

func TestPortMessage(t *testing.T) {
	known := &portError{addr: "127.0.0.1:1080", owner: "ssh.exe", err: errors.New("bind: in use")}
	unknown := &portError{addr: "127.0.0.1:1080", ui: true, err: syscall.Errno(10013)}
	for _, c := range []struct{ got, want string }{
		{known.message(false), "its proxy, 127.0.0.1:1080, is already used by ssh.exe"},
		{known.message(true), "son proxy, 127.0.0.1:1080, est déjà utilisée par ssh.exe"},
		{unknown.message(false), "its interface, 127.0.0.1:1080, is not available"},
		{unknown.message(true), "son interface, 127.0.0.1:1080, n'est pas disponible"},
		{unknown.message(false), unknown.err.Error()},
		{unknown.message(true), unknown.err.Error()},
	} {
		if !strings.Contains(c.got, c.want) {
			t.Errorf("%q does not say %q", c.got, c.want)
		}
	}
}
