package proxy

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/NassB/dualnet/internal/links"
	M "github.com/xjasonlyu/tun2socks/v2/metadata"
	"github.com/xjasonlyu/tun2socks/v2/tunnel"
	"github.com/xjasonlyu/tun2socks/v2/tunnel/statistic"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

func TestTunDialer(t *testing.T) {
	a := links.New("a", net.IPv4(127, 0, 0, 1))
	d := TunDialer{S: &Server{Pool: links.PoolOf(a)}}

	// TCP: echo server
	ln, _ := net.Listen("tcp4", "127.0.0.1:0")
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			buf := make([]byte, 4)
			n, _ := c.Read(buf)
			c.Write(buf[:n])
			c.Close()
		}
	}()
	ap := netip.MustParseAddrPort(ln.Addr().String())
	c, err := d.DialContext(context.Background(), &M.Metadata{Network: M.TCP, DstIP: ap.Addr(), DstPort: ap.Port()})
	if err != nil {
		t.Fatal(err)
	}
	if a.Active.Load() != 1 {
		t.Fatalf("active = %d, want 1 while open", a.Active.Load())
	}
	c.Write([]byte("ping"))
	buf := make([]byte, 4)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if n, _ := c.Read(buf); string(buf[:n]) != "ping" {
		t.Fatalf("echo = %q", buf[:n])
	}
	c.Close()
	c.Close()
	if a.Active.Load() != 0 {
		t.Fatalf("active = %d after close, want 0", a.Active.Load())
	}

	// UDP: echo server
	us, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer us.Close()
	go func() {
		b := make([]byte, 16)
		n, from, err := us.ReadFrom(b)
		if err == nil {
			us.WriteTo(b[:n], from)
		}
	}()
	uap := netip.MustParseAddrPort(us.LocalAddr().String())
	pc, err := d.DialUDP(&M.Metadata{Network: M.UDP, DstIP: uap.Addr(), DstPort: uap.Port()})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	pc.WriteTo([]byte("dns?"), us.LocalAddr())
	pc.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := pc.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "dns?" {
		t.Fatalf("udp echo = %q, %v", buf[:n], err)
	}
	if a.BytesIn.Load() == 0 || a.BytesOut.Load() == 0 {
		t.Fatal("UDP bytes not counted on the link")
	}

	// IPv6 is refused (applications fall back to IPv4)
	if _, err := d.DialContext(context.Background(), &M.Metadata{Network: M.TCP, DstIP: netip.MustParseAddr("2a01::1"), DstPort: 443}); err == nil {
		t.Fatal("IPv6 TCP should be refused")
	}
}

// UDP flows (HTTP/3, games, calls) are spread over the links like TCP
// connections: open ones count as load while they move data. DNS lookups do not.
func TestUDPFlowsAreSpread(t *testing.T) {
	a, b := links.New("a", net.IPv4(127, 0, 0, 1)), links.New("b", net.IPv4(127, 0, 0, 1)) // macOS has no 127.0.0.2
	s := &Server{Pool: links.PoolOf(a, b), BusyWindow: 300 * time.Millisecond}
	d := TunDialer{S: s}
	us, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer us.Close()
	to := us.LocalAddr().(*net.UDPAddr).AddrPort()
	open := func(port uint16) *countingPacketConn {
		pc, err := d.DialUDP(&M.Metadata{Network: M.UDP, DstIP: to.Addr(), DstPort: port})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pc.Close() })
		return pc.(*countingPacketConn)
	}

	for i := 0; i < 5; i++ {
		open(53).WriteTo([]byte("dns"), us.LocalAddr())
	}
	if n := a.Busy(time.Minute) + b.Busy(time.Minute); n != 0 {
		t.Errorf("DNS lookups count as %d busy connections, want 0", n)
	}

	var flows []*countingPacketConn
	for i := 0; i < 20; i++ {
		flows = append(flows, open(to.Port()))
	}
	// about half each: scores within 10 % are a tie, which may favour one link a little
	if na, nb := a.Active.Load(), b.Active.Load(); na+nb != 20 || na < 8 || nb < 8 {
		t.Errorf("20 UDP flows over two equal links: %d and %d, want about 10 each", na, nb)
	}

	// idle flows are not load; one that sends or receives again is
	time.Sleep(400 * time.Millisecond)
	if n := a.Busy(s.busyWindow()) + b.Busy(s.busyWindow()); n != 0 {
		t.Errorf("%d idle flows still count as busy", n)
	}
	flows[0].WriteTo([]byte("x"), us.LocalAddr())
	if n := flows[0].link.Busy(s.busyWindow()); n != 1 {
		t.Errorf("a flow that sends counts as %d, want 1", n)
	}
	time.Sleep(400 * time.Millisecond)
	us.WriteTo([]byte("y"), flows[1].LocalAddr())
	flows[1].SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := flows[1].ReadFrom(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	if n := flows[1].link.Busy(s.busyWindow()); n != 1 {
		t.Errorf("a flow that receives counts as %d, want 1", n)
	}

	for _, f := range flows {
		f.Close()
		f.Close()
	}
	if a.Busy(time.Minute)+b.Busy(time.Minute) != 0 || a.Active.Load() != 0 || b.Active.Load() != 0 {
		t.Error("closed flows are still counted")
	}
}

// capturedUDP stands for a UDP flow captured from an application (the network
// stack's side of it); closed tells when the tunnel lets it go.
type capturedUDP struct {
	*net.UDPConn
	id     stack.TransportEndpointID
	closed chan struct{}
}

func (c *capturedUDP) ID() *stack.TransportEndpointID { return &c.id }
func (c *capturedUDP) Close() error {
	close(c.closed)
	return c.UDPConn.Close()
}

// When a link stops working, a UDP flow that receives nothing on it is closed:
// otherwise a game or a call that keeps sending would stay on the dead link. The
// tunnel then lets the captured flow go, and the application's next datagrams
// open a new one, over another link. A flow that still receives is kept.
func TestStalledUDPFlowLeavesDeadLink(t *testing.T) {
	lo := net.IPv4(127, 0, 0, 1)
	listen := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: lo})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	server, app := listen(), listen()
	dst := server.LocalAddr().(*net.UDPAddr)
	md := &M.Metadata{Network: M.UDP, DstIP: dst.AddrPort().Addr(), DstPort: uint16(dst.Port)}

	a, b := links.New("a", lo), links.New("b", lo)
	b.SetHealthy(false) // every flow starts on a
	d := TunDialer{S: &Server{Pool: links.PoolOf(a, b)}}

	// a flow that receives
	alive, err := d.DialUDP(md)
	if err != nil {
		t.Fatal(err)
	}
	defer alive.Close()

	// a flow that only sends, through the real tunnel
	tun := tunnel.New(d, statistic.DefaultManager)
	tun.ProcessAsync()
	defer tun.Close()
	stackSide, err := net.DialUDP("udp4", &net.UDPAddr{IP: lo}, app.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	flow := &capturedUDP{UDPConn: stackSide, closed: make(chan struct{}), id: stack.TransportEndpointID{
		LocalAddress: tcpip.AddrFrom4([4]byte{127, 0, 0, 1}), LocalPort: uint16(dst.Port),
		RemoteAddress: tcpip.AddrFrom4([4]byte{127, 0, 0, 1}), RemotePort: 1,
	}}
	tun.HandleUDP(flow)
	send := func() { app.WriteTo([]byte("x"), stackSide.LocalAddr()) }
	send()
	server.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := server.ReadFrom(make([]byte, 16)); err != nil {
		t.Fatal("the flow does not reach the server:", err)
	}

	// the link dies; one flow still receives, the other keeps sending
	a.SetHealthy(false)
	b.SetHealthy(true)
	time.Sleep(300 * time.Millisecond)
	send()
	server.WriteTo(nil, alive.LocalAddr()) // an empty datagram (a keepalive) counts too
	alive.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := alive.ReadFrom(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	if n := a.CloseStalled(200 * time.Millisecond); n != 1 {
		t.Errorf("%d flows closed, want only the one that receives nothing", n)
	}
	if _, err := alive.WriteTo([]byte("x"), dst); err != nil {
		t.Error("a flow that receives must be kept:", err)
	}
	send()
	select {
	case <-flow.closed:
	case <-time.After(2 * time.Second):
		t.Error("the application's flow is still tied to the dead link")
	}
	if n := a.Active.Load(); n != 1 {
		t.Errorf("%d flows counted on the dead link, want 1", n)
	}

	next, err := d.DialUDP(md)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if l := next.(*countingPacketConn).link; l != b {
		t.Errorf("the next flow uses link %s, want b", l.Name)
	}
}
