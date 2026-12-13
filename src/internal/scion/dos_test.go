package scion

// Regression test: a misaddressed SCION packet (wrong destination port in
// the inner SCION header) must NOT kill the transport's QUIC listener.

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/scionproto/scion/pkg/addr"
	"github.com/scionproto/scion/pkg/snet"
)

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}

func mustOpenRaw(t *testing.T, ip net.IP, port int) *snet.SCIONPacketConn {
	t.Helper()
	network := &snet.SCIONNetwork{
		Topology: snet.Topology{
			LocalIA:   addr.MustIAFrom(1, 0xff0000000009),
			PortRange: snet.TopologyPortRange{Start: 1024, End: 65535},
		},
	}
	pc, err := network.OpenRaw(context.Background(), &net.UDPAddr{IP: ip, Port: port})
	if err != nil {
		t.Fatalf("openraw: %v", err)
	}
	t.Cleanup(func() { pc.Close() })
	return pc.(*snet.SCIONPacketConn)
}

func TestListenerSurvivesMisaddressedPacket(t *testing.T) {
	iaA, _ := addr.ParseIA("1-ff00:0:1")
	portA := freeUDPPort(t)
	hosts := map[addr.IA]*net.UDPAddr{
		iaA: {IP: net.IP{127, 0, 0, 1}, Port: portA},
	}
	keyA, idA := newPeerKey(t)
	keyB, _ := newPeerKey(t)
	trA := newTestTransport(t, iaA, keyA, portA, stubQuerier{hosts: hosts})
	trB := newTestTransport(t, iaA, keyB, 0, stubQuerier{hosts: hosts}) // same IA: no path needed

	lnMA, err := localBindMultiaddr(iaA, net.IP{127, 0, 0, 1}, portA)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := trA.Listen(lnMA)
	if err != nil {
		t.Fatal(err)
	}

	// Fire a garbage SCION packet at the listener: wrong inner destination.
	go func() {
		raw, err := snet.NewCookedConn(
			mustOpenRaw(t, net.IP{127, 0, 0, 1}, 0),
			snet.Topology{LocalIA: iaA, PortRange: snet.TopologyPortRange{Start: 1024, End: 65535}},
		)
		if err != nil {
			return
		}
		wrongDst := &snet.UDPAddr{
			IA:   iaA,
			Host: &net.UDPAddr{IP: net.IP{127, 0, 0, 1}, Port: portA + 1}, // wrong port
		}
		for i := 0; i < 5; i++ {
			_, _ = raw.WriteTo([]byte("garbage-packet"), wrongDst)
			time.Sleep(20 * time.Millisecond)
		}
		raw.Close()
	}()

	// The listener must still accept connections afterwards.
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		c.AcceptStream()
	}()

	dialMA, _ := ToScionMultiaddr(&snet.UDPAddr{IA: iaA, Host: &net.UDPAddr{IP: net.IP{127, 0, 0, 1}, Port: portA}})
	time.Sleep(150 * time.Millisecond) // let garbage land first
	done := make(chan error, 1)
	go func() {
		ctx, cancel := contextWithTimeout(8 * time.Second)
		defer cancel()
		c, err := trB.Dial(ctx, dialMA, idA)
		if err != nil {
			done <- err
			return
		}
		done <- nil
		c.Close()
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dial after misaddressed packets failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("listener dead after misaddressed packets")
	}
}
