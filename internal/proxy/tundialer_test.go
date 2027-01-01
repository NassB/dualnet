package proxy

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/NassB/dualnet/internal/links"
	M "github.com/xjasonlyu/tun2socks/v2/metadata"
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
