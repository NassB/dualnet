// dualnet combines several internet connections (e.g. Wi-Fi box + USB phone tethering)
// on one Windows PC, without any remote server:
//
//	dualnet interfaces                 list network interfaces
//	dualnet get [options] <url>        download one file over all links at once
//	dualnet proxy [options]            local SOCKS5/HTTP proxy spreading connections
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/NassB/dualnet/internal/doctor"
	"github.com/NassB/dualnet/internal/download"
	"github.com/NassB/dualnet/internal/links"
	"github.com/NassB/dualnet/internal/notify"
	"github.com/NassB/dualnet/internal/proxy"
	"github.com/NassB/dualnet/internal/store"
	"github.com/NassB/dualnet/internal/sysproxy"
	"github.com/NassB/dualnet/internal/ui"
	"github.com/NassB/dualnet/internal/update"
	"github.com/NassB/dualnet/internal/wifi"
)

// version is set at build time: go build -ldflags "-X main.version=v1.2.3".
var version = "dev"

// build is the CI build number, set at build time like version
// (-X main.build=57); empty for a local build.
var build = ""

// versionLine is "v0.10.0 (build 57)", or just the version without a build number.
func versionLine() string {
	if build == "" {
		return version
	}
	return version + " (build " + build + ")"
}

func usage() {
	fmt.Fprintln(os.Stderr, `dualnet — combine several internet connections

Usage:
  dualnet       (no argument: notification-area icon, as administrator)
  dualnet ui    [-if ...] [-listen 127.0.0.1:8090] [-proxy 127.0.0.1:1080] [-dir folder] [-sticky 0] [-system-proxy] [-transparent]
  dualnet window [http://127.0.0.1:8090]   (window for a running dualnet)
  dualnet doctor
  dualnet install   [-dir folder]      (administrator: copy to Program Files, Start Menu, Apps & features)
  dualnet uninstall [-purge] [-force]   (administrator: remove all of it; -purge also deletes your data)
  dualnet version
  dualnet interfaces
  dualnet get   [-if "Wi-Fi,Ethernet 2"] [-o file] [-chunk 4] [-workers 4] <url>
  dualnet proxy [-if "Wi-Fi,Ethernet 2"] [-listen 127.0.0.1:1080] [-sticky 10m] [-system-proxy] [-auth user:password] [-allow 192.168.1.0/24]`)
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		// Double-click on dualnet.exe: run in the notification area.
		os.Args = append(os.Args, "tray")
	}
	// SIGTERM is what Windows sends when the console window is closed.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch os.Args[1] {
	case "doctor":
		os.Exit(runDoctor(ctx))

	case "install":
		os.Exit(runInstall(os.Args[2:]))

	case "uninstall":
		os.Exit(runUninstall(os.Args[2:]))

	case "version", "-v", "--version":
		fmt.Println("dualnet", versionLine())

	case "interfaces":
		lines, err := links.ListAll()
		check(err)
		fmt.Println(strings.Join(lines, "\n"))
		if ls, err := links.Discover(nil); err == nil {
			fmt.Println("\nAutomatic selection:")
			for _, l := range ls {
				fmt.Println("  ", l)
			}
		}
		e := doctor.Env{}
		e.UseSystem()
		for _, ck := range doctor.Run(doctor.Env{IPhone: e.IPhone}) {
			if ck.ID == "iphone" {
				fmt.Println("\n" + ck.Text)
			}
		}

	case "get":
		fs := flag.NewFlagSet("get", flag.ExitOnError)
		ifs := fs.String("if", "", "interfaces to use (names or IPs, comma-separated)")
		out := fs.String("o", "", "output file")
		chunk := fs.Int("chunk", 2, "chunk size in MB")
		workers := fs.Int("workers", 4, "parallel connections per link")
		fs.Parse(os.Args[2:])
		if fs.NArg() != 1 {
			usage()
		}
		ls := discover(*ifs)
		check(download.Run(ctx, ls, download.Options{
			URL:           fs.Arg(0),
			Output:        *out,
			ChunkSize:     int64(*chunk) << 20,
			WorkersPerLnk: *workers,
		}))

	case "proxy":
		fs := flag.NewFlagSet("proxy", flag.ExitOnError)
		ifs := fs.String("if", "", "interfaces to use (names or IPs, comma-separated)")
		listen := fs.String("listen", "127.0.0.1:1080", "listen address")
		sticky := fs.Duration("sticky", 10*time.Minute, "keep a site on the same link for this long")
		sys := fs.Bool("system-proxy", false, "point the Windows proxy to dualnet (restored on exit)")
		auth := fs.String("auth", os.Getenv("DUALNET_PROXY_AUTH"), `require "user:password" from clients (or set DUALNET_PROXY_AUTH, which keeps the password out of the process list)`)
		allow := fs.String("allow", "", "only accept clients from these networks, comma-separated (e.g. 192.168.1.0/24,10.0.0.5)")
		fs.Parse(os.Args[2:])
		restoreStale()
		pool := watchPool(ctx, *ifs)
		st := store.Open(store.DefaultDir())
		s := &proxy.Server{Pool: pool, Sticky: func() time.Duration { return *sticky }, DomainRule: st.DomainRuleLink}
		if *auth != "" {
			user, pass, ok := strings.Cut(*auth, ":")
			if !ok || user == "" || pass == "" {
				check(fmt.Errorf(`-auth must look like "user:password"`))
			}
			s.Username, s.Password = user, pass
		}
		nets, err := proxy.ParseAllow(*allow)
		check(err)
		s.Allow = nets
		if *sys {
			check(sysproxy.Enable(*listen))
			fmt.Println("Windows proxy set to", *listen, "(restored on exit)")
		}
		go exitRestoring(ctx)
		check(s.ListenAndServe(*listen))

	case "ui":
		fs := flag.NewFlagSet("ui", flag.ExitOnError)
		cfg := uiConfig{}
		fs.StringVar(&cfg.ifs, "if", "", "interfaces to use (names or IPs, comma-separated)")
		fs.StringVar(&cfg.listen, "listen", "127.0.0.1:8090", "web interface address")
		fs.StringVar(&cfg.proxyAddr, "proxy", "127.0.0.1:1080", `proxy address ("" to disable)`)
		home, _ := os.UserHomeDir()
		fs.StringVar(&cfg.dir, "dir", filepath.Join(home, "Downloads"), "download folder")
		open := fs.Bool("open", true, "open the browser")
		fs.DurationVar(&cfg.sticky, "sticky", 10*time.Minute, "keep a site on the same link (0 = spread every connection: best for downloads), until a choice is made in Settings")
		fs.BoolVar(&cfg.systemProxy, "system-proxy", false, "point the Windows proxy to dualnet at startup (restored on exit)")
		fs.BoolVar(&cfg.transparent, "transparent", false, "capture all PC traffic with a virtual adapter (administrator)")
		fs.Parse(os.Args[2:])
		setupLog(true)
		app, err := startUI(ctx, cfg)
		check(err)
		fmt.Println("Interface:", app.url)
		if *open {
			if err := ui.OpenBrowser(app.url); err != nil {
				log.Printf("opening browser: %v", err)
			}
		}
		go exitRestoring(ctx)
		check(app.serve())

	case "window":
		// Opens dualnet's window on an already running instance (no admin needed).
		url := trayURL
		if len(os.Args) > 2 {
			url = os.Args[2]
		}
		openWindow(url)

	case "tray":
		setupLog(false)
		log.Println("dualnet started (notification area)")
		runTray(ctx, len(os.Args) > 2 && os.Args[2] == "-hidden")

	default:
		usage()
	}
}

type uiConfig struct {
	ifs, listen, proxyAddr, dir string
	sticky                      time.Duration
	systemProxy, transparent    bool
	// app mode (double-click): follow the saved main switch instead of the flags
	app bool
}

type uiApp struct {
	url   string
	tun   *ui.TunControl
	srv   *ui.Server
	serve func() error
}

// startUI starts the link pool, proxy, transparent mode (if asked), history and
// the web server's listener. cleanup is set to undo it all on exit.
func startUI(ctx context.Context, cfg uiConfig) (*uiApp, error) {
	// Opened before anything else starts: if a port is taken, nothing is to be undone.
	ln, proxyLn, err := listenBoth(cfg.listen, cfg.proxyAddr)
	if err != nil {
		return nil, err
	}
	restoreStale()
	if cfg.proxyAddr != "" {
		sysproxy.ClearOurs(cfg.proxyAddr) // leftover from an earlier run
	}
	pool := watchPool(ctx, cfg.ifs)
	proxyAddrInUse = cfg.proxyAddr
	st := store.Open(store.DefaultDir())
	sticky := func() time.Duration { return st.Sticky(cfg.sticky) }
	p := &proxy.Server{Pool: pool, Sticky: sticky, Rules: st.RuleLinks, AppLimit: st.RuleLimit, AppUpLimit: st.RuleUpLimit, Overflow: st.IsOverflow, DomainRule: st.DomainRuleLink}
	if proxyLn != nil {
		go func() { check(p.Serve(proxyLn)) }()
	}
	for _, l := range pool.All() {
		st.ApplyLimit(l)
	}
	seedSpeed := func(l *links.Link) {
		if r, ok := st.SpeedTest(l.Name); ok {
			p.SetSpeedTest(l, r.Mbps, r.At)
		}
	}
	for _, l := range pool.All() {
		seedSpeed(l)
	}
	prevChange := pool.OnChange
	notifier := &notify.Notifier{Enabled: st.NotifyEnabled, French: windowsFrench}
	journal := &ui.Journal{}
	pool.OnChange = func(l *links.Link, ev string) {
		journal.Add(l.Name, ev)
		if ev == links.EventAdded {
			st.ApplyLimit(l)
			seedSpeed(l)
		}
		prevChange(l, ev)
		notifier.LinkEvent(l.Name, ev, len(pool.Up()))
	}
	go st.Run(ctx, pool)
	go st.FollowWifi(ctx, pool, 10*time.Second, wifi.CurrentSSID, func(ssid, profile string) {
		log.Printf("Wi-Fi %q: profile %q applied", ssid, profile)
		journal.Add(ssid, "profile:"+profile)
	})
	checker := &update.Checker{Current: version, Repo: "NassB/dualnet", Enabled: st.UpdateCheckEnabled}
	go checker.Run(ctx, 24*time.Hour)
	tun := &ui.TunControl{Proxy: p}
	cleanup = func() {
		tun.Stop()
		st.Record(pool.All(), time.Now())
		st.Save()
	}
	if cfg.transparent && (!cfg.app || st.Enabled()) {
		if err := tun.Set(true); err != nil {
			return nil, err
		}
		fmt.Println("Transparent mode on: all IPv4 traffic goes through dualnet.")
	}
	if cfg.systemProxy && cfg.proxyAddr != "" {
		if err := sysproxy.Enable(cfg.proxyAddr); err != nil {
			return nil, err
		}
	}
	srv := &ui.Server{Pool: pool, ProxyAddr: cfg.proxyAddr, OutDir: cfg.dir, Sticky: sticky, Tun: tun, Store: st, Version: versionLine(), Update: checker, Notify: notifier, Journal: journal, Autostart: autostartHooks(),
		OnSettings: func() { st.RememberLimits(pool.All()) }}
	return &uiApp{
		url:   "http://" + ln.Addr().String(),
		tun:   tun,
		srv:   srv,
		serve: func() error { return http.Serve(ln, srv.Handler()) },
	}, nil
}

// shutdown undoes every system change and exits.
func shutdown(code int) {
	cleanup()
	if sysproxy.Pending() {
		sysproxy.Disable()
	}
	sysproxy.ClearOurs(proxyAddrInUse)
	os.Exit(code)
}

// watchPool discovers the links and keeps them current (every 2 s) while dualnet runs.
func watchPool(ctx context.Context, sel string) *links.Pool {
	var parts []string
	if sel != "" {
		parts = strings.Split(sel, ",")
	}
	pool := links.NewPool(parts)
	fmt.Println("Connected links:")
	for _, l := range pool.Up() {
		fmt.Println("  ", l)
	}
	if len(pool.Up()) < 2 {
		fmt.Println("Only one link for now: others are added as soon as they connect.")
	}
	pool.OnChange = func(l *links.Link, ev string) { log.Printf("Link %s: %s", l, ev) }
	go pool.Watch(ctx, 2*time.Second)
	go pool.Health(ctx, 5*time.Second)
	return pool
}

func discover(sel string) []*links.Link {
	var parts []string
	if sel != "" {
		parts = strings.Split(sel, ",")
	}
	ls, err := links.Discover(parts)
	check(err)
	fmt.Println("Links used:")
	for _, l := range ls {
		fmt.Println("  ", l)
	}
	if len(ls) < 2 {
		fmt.Println("Warning: only one link found, nothing to combine.")
	}
	return ls
}

// restoreStale puts back the Windows proxy settings if a previous dualnet run was
// killed while it had them pointing to itself.
func restoreStale() {
	if sysproxy.Pending() {
		if err := sysproxy.Disable(); err == nil {
			fmt.Println("Restored the Windows proxy left by a previous session.")
		}
	}
}

// exitRestoring waits for Ctrl+C / window close, restores the proxy, then exits.
func exitRestoring(ctx context.Context) {
	<-ctx.Done()
	fmt.Println("Stopping: Windows settings restored.")
	shutdown(0)
}

// proxyAddrInUse is dualnet's proxy address, so a Windows proxy left pointing
// to it can be cleared on exit.
var proxyAddrInUse = "127.0.0.1:1080"

// cleanup undoes system changes on exit (transparent mode adapter).
var cleanup = func() {}

func check(err error) {
	if err != nil {
		log.Println("Error:", err)
		// A busy port: nothing was started, and the Windows proxy may belong to
		// the dualnet that already runs.
		if pe := (*portError)(nil); !errors.As(err, &pe) {
			cleanup()
			sysproxy.Disable()
		}
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

// runDoctor checks the installation and prints a report. Exit code 1 if
// something failed, so it can be used in scripts.
func runDoctor(ctx context.Context) int {
	pool := links.NewPool(nil)
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, l := range pool.All() {
		wg.Add(1)
		go func(l *links.Link) {
			defer wg.Done()
			if !l.Probe(ctx) { // two failures in a row mark a link as not answering
				l.Probe(ctx)
			}
		}(l)
	}
	wg.Wait()

	const proxyAddr = "127.0.0.1:1080"
	env := doctor.Env{Pool: pool, ProxyAddr: proxyAddr, DataDir: store.DefaultDir()}
	env.UseSystem()
	env.TunOn = env.AdapterUp("dualnet") // another dualnet instance running in transparent mode
	if c, err := net.DialTimeout("tcp", "127.0.0.1:8090", time.Second); err == nil {
		c.Close() // a running instance: a Windows proxy pointing to it is legitimate
		env.PowerMode = "proxy"
	}
	if autostartSupported {
		env.Autostart = autostartEnabled
	}
	checks := doctor.Run(env)
	fmt.Print(doctor.Format(checks))
	if doctor.Worst(checks) == doctor.Fail {
		return 1
	}
	return 0
}
