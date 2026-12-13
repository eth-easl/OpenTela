package scion

// transport_test.go runs the full QUIC-over-SCION stack in loopback without
// any SCION infrastructure: two transports with fabricated topologies on
// distinct (fake) ISD-ASes exchange real SCION packets over localhost UDP
// sockets, driven by a stub path querier standing in for sciond.

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	tpt "github.com/libp2p/go-libp2p/core/transport"
	"github.com/multiformats/go-multiaddr"
	"github.com/scionproto/scion/pkg/addr"
	"github.com/scionproto/scion/pkg/snet"
	scionpath "github.com/scionproto/scion/pkg/snet/path"
)

func init() {
	// common.Logger is initialized by package init in internal/common; tests
	// inherit it.
}

// stubQuerier returns a single "direct" path whose underlay next hop is the
// destination host itself — what loopback delivery needs.
type stubQuerier struct {
	hosts map[addr.IA]*net.UDPAddr
}

func (q stubQuerier) Query(_ context.Context, dst addr.IA) ([]snet.Path, error) {
	host, ok := q.hosts[dst]
	if !ok {
		return nil, nil
	}
	return []snet.Path{stubPath{next: host}}, nil
}

type stubPath struct {
	next *net.UDPAddr
}

func (p stubPath) UnderlayNextHop() *net.UDPAddr { return p.next }
func (p stubPath) Dataplane() snet.DataplanePath { return scionpath.Empty{} }
func (p stubPath) Source() addr.IA               { return 0 }
func (p stubPath) Destination() addr.IA          { return 0 }
func (p stubPath) Metadata() *snet.PathMetadata  { return nil }

var _ snet.Path = stubPath{}

// freeUDPPort finds a free loopback port (with the usual TOCTOU caveat).
func freeUDPPort(t testing.TB) int {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IP{127, 0, 0, 1}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).Port
}

func newTestTransportTB(tb testing.TB, ia addr.IA, key ic.PrivKey, port int, querier snet.PathQuerier) *Transport {
	tb.Helper()
	tr, err := NewTransport(Config{
		Topology: snet.Topology{
			LocalIA:   ia,
			PortRange: snet.TopologyPortRange{Start: 1024, End: 65535},
		},
		Querier:      querier,
		BindIP:       "127.0.0.1",
		ListenPort:   uint16(port),
		PathCacheTTL: 5 * time.Second,
	}, key, nil, nil)
	if err != nil {
		tb.Fatalf("NewTransport(%s): %v", ia, err)
	}
	tb.Cleanup(func() { tr.Close() })
	return tr
}

func newTestTransport(t *testing.T, ia addr.IA, key ic.PrivKey, port int, querier snet.PathQuerier) *Transport {
	t.Helper()
	tr, err := NewTransport(Config{
		Topology: snet.Topology{
			LocalIA:   ia,
			PortRange: snet.TopologyPortRange{Start: 1024, End: 65535},
		},
		Querier:      querier,
		BindIP:       "127.0.0.1",
		ListenPort:   uint16(port),
		PathCacheTTL: 5 * time.Second,
	}, key, nil, nil)
	if err != nil {
		t.Fatalf("NewTransport(%s): %v", ia, err)
	}
	t.Cleanup(func() { tr.Close() })
	return tr
}

func newPeerKey(t testing.TB) (ic.PrivKey, peer.ID) {
	t.Helper()
	key, _, err := ic.GenerateEd25519Key(nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, id
}

func TestScionMultiaddrRoundTrip(t *testing.T) {
	ia, err := addr.ParseIA("20-ffaa:0:1102")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{
		"127.0.0.1",
		"192.168.1.20",
		"2001:db8::1",
	} {
		ip := net.ParseIP(m)
		if ip == nil {
			t.Fatalf("bad ip %q", m)
		}
		orig := &snet.UDPAddr{IA: ia, Host: &net.UDPAddr{IP: ip, Port: 31001}}
		ma_, err := ToScionMultiaddr(orig)
		if err != nil {
			t.Fatalf("ToScionMultiaddr(%s): %v", m, err)
		}
		if !DialMatcher.Matches(ma_) {
			t.Fatalf("DialMatcher does not match %s", ma_)
		}
		back, err := FromScionMultiaddr(ma_)
		if err != nil {
			t.Fatalf("FromScionMultiaddr(%s): %v", ma_, err)
		}
		if !back.IA.Equal(orig.IA) || !back.Host.IP.Equal(orig.Host.IP) || back.Host.Port != orig.Host.Port {
			t.Fatalf("round trip mismatch: %v vs %v", back, orig)
		}
	}
}

func TestFromScionMultiaddrRejectsMissingParts(t *testing.T) {
	cases := []string{
		"/scion/20-ffaa:0:1102/udp/31000/scion-quic", // no host
		"/ip4/127.0.0.1/udp/31000/scion-quic",        // no scion component
	}
	for _, c := range cases {
		maddr, err := multiaddr.NewMultiaddr(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := FromScionMultiaddr(maddr); err == nil {
			t.Errorf("expected error for %q", c)
		}
	}
	// Invalid ISD-AS values are rejected at multiaddr parse time by the
	// protocol transcoder.
	if _, err := multiaddr.NewMultiaddr("/scion/not-a-valid-ia/ip4/127.0.0.1/udp/1"); err == nil {
		t.Errorf("expected multiaddr parse error for invalid ISD-AS")
	}
}

// TestTransportLoopback exercises Dial/Listen/stream I/O directly, without
// a libp2p swarm.
func TestTransportLoopback(t *testing.T) {
	iaA, _ := addr.ParseIA("1-ff00:0:1")
	iaB, _ := addr.ParseIA("1-ff00:0:2")

	portA := freeUDPPort(t)
	hosts := map[addr.IA]*net.UDPAddr{
		iaA: {IP: net.IP{127, 0, 0, 1}, Port: portA},
	}
	querier := stubQuerier{hosts: hosts}

	keyA, idA := newPeerKey(t)
	keyB, idB := newPeerKey(t)

	trA := newTestTransport(t, iaA, keyA, portA, stubQuerier{hosts: hosts})
	trB := newTestTransport(t, iaB, keyB, 0, querier)

	listenMA, err := localBindMultiaddr(iaA, net.IP{127, 0, 0, 1}, portA)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := trA.Listen(listenMA)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	// Accept in the background; echo one message.
	type acceptResult struct {
		conn io.ReadWriteCloser
		err  error
	}
	accepted := make(chan acceptResult, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			accepted <- acceptResult{err: err}
			return
		}
		stream, err := c.AcceptStream()
		if err != nil {
			accepted <- acceptResult{err: err}
			return
		}
		accepted <- acceptResult{conn: stream}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := trB.Dial(ctx, ln.Multiaddr(), idA)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	if c.RemotePeer() != idA {
		t.Fatalf("remote peer %s, want %s", c.RemotePeer(), idA)
	}
	if c.LocalPeer() != idB {
		t.Fatalf("local peer %s, want %s", c.LocalPeer(), idB)
	}

	stream, err := c.OpenStream(ctx)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if _, err := stream.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}

	res := <-accepted
	if res.err != nil {
		t.Fatalf("Accept: %v", res.err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(res.conn, buf); err != nil {
		t.Fatalf("server read: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("server got %q", buf)
	}
	if _, err := res.conn.Write([]byte("pong")); err != nil {
		t.Fatalf("server write: %v", err)
	}

	reply := make([]byte, 4)
	if _, err := io.ReadFull(stream, reply); err != nil {
		t.Fatalf("client read: %v", err)
	}
	if string(reply) != "pong" {
		t.Fatalf("client got %q", reply)
	}
}

// TestLibp2pHostOverScion runs two real libp2p hosts wired only over the
// SCION transport and verifies stream + identify behaviour end-to-end.
func TestLibp2pHostOverScion(t *testing.T) {
	iaA, _ := addr.ParseIA("1-ff00:0:1")
	iaB, _ := addr.ParseIA("1-ff00:0:2")

	portA := freeUDPPort(t)
	hosts := map[addr.IA]*net.UDPAddr{
		iaA: {IP: net.IP{127, 0, 0, 1}, Port: portA},
	}
	querier := stubQuerier{hosts: hosts}

	keyA, idA := newPeerKey(t)
	keyB, _ := newPeerKey(t)

	trA := newTestTransport(t, iaA, keyA, portA, stubQuerier{hosts: hosts})
	trB := newTestTransport(t, iaB, keyB, 0, querier)

	listenMA, err := localBindMultiaddr(iaA, net.IP{127, 0, 0, 1}, portA)
	if err != nil {
		t.Fatal(err)
	}

	hA, err := libp2p.New(
		libp2p.Identity(keyA),
		libp2p.Transport(func() tpt.Transport { return trA }),
		libp2p.ListenAddrStrings(listenMA.String()),
		libp2p.DisableRelay(),
	)
	if err != nil {
		t.Fatalf("libp2p.New(A): %v", err)
	}
	t.Cleanup(func() { hA.Close() })

	hB, err := libp2p.New(
		libp2p.Identity(keyB),
		libp2p.Transport(func() tpt.Transport { return trB }),
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
	)
	if err != nil {
		t.Fatalf("libp2p.New(B): %v", err)
	}
	t.Cleanup(func() { hB.Close() })

	hA.SetStreamHandler("/scion-test/1.0", func(s network.Stream) {
		defer s.Close()
		buf := make([]byte, 64)
		n, _ := s.Read(buf)
		_, _ = s.Write(buf[:n])
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := hB.Connect(ctx, peer.AddrInfo{
		ID:    idA,
		Addrs: []multiaddr.Multiaddr{hA.Addrs()[0]},
	}); err != nil {
		t.Fatalf("Connect: %v", err)
	}

	stream, err := hB.NewStream(ctx, idA, "/scion-test/1.0")
	if err != nil {
		t.Fatalf("NewStream: %v", err)
	}
	defer stream.Close()

	msg := []byte("hello over scion")
	if _, err := stream.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := stream.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	reply, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(reply) != string(msg) {
		t.Fatalf("echo mismatch: %q != %q", reply, msg)
	}

	// Verify identify propagated the SCION address.
	found := false
	for _, a := range hB.Peerstore().Addrs(idA) {
		if IsValidScionMultiaddr(a) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no SCION address in peerstore for %s: %v", idA, hB.Peerstore().Addrs(idA))
	}
}
