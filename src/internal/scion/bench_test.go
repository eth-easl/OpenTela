package scion

// bench_test.go measures the cost of the SCION transport relative to the
// built-in libp2p transports, all on loopback (no SCION infrastructure
// needed). Loopback numbers isolate the userspace stack cost: SCION packet
// serialization/parsing, the extra header bytes and the loss of GSO/GRO on
// the non-OOB snet socket. Run:
//
//	go test -bench . -benchtime 100x -run '^$' ./internal/scion/

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"io"
	"net"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	tpt "github.com/libp2p/go-libp2p/core/transport"
	"github.com/scionproto/scion/pkg/addr"
)

// benchPair is a connected host pair with an echo/discard protocol ready.
type benchPair struct {
	a, b host.Host
	aID  peer.ID
}

// discardProtocol reads everything on the stream and counts bytes.
const discardID protocol.ID = "/bench/discard/1.0"
const echoID protocol.ID = "/bench/echo/1.0"

func newScionHosts(tb testing.TB) *benchPair {
	iaA, _ := addr.ParseIA("1-ff00:0:1")
	iaB, _ := addr.ParseIA("1-ff00:0:2")
	portA := freeUDPPort(tb)
	hosts := map[addr.IA]*net.UDPAddr{
		iaA: {IP: net.IP{127, 0, 0, 1}, Port: portA},
	}

	keyA, idA := newPeerKey(tb)
	keyB, _ := newPeerKey(tb)

	listenMA, err := localBindMultiaddr(iaA, net.IP{127, 0, 0, 1}, portA)
	if err != nil {
		tb.Fatal(err)
	}
	trA := newTestTransportTB(tb, iaA, keyA, portA, stubQuerier{hosts: hosts})
	trB := newTestTransportTB(tb, iaB, keyB, 0, stubQuerier{hosts: hosts})

	hA, err := libp2p.New(
		libp2p.Identity(keyA),
		libp2p.Transport(func() tpt.Transport { return trA }),
		libp2p.ListenAddrStrings(listenMA.String()),
		libp2p.DisableRelay(),
	)
	if err != nil {
		tb.Fatal(err)
	}
	hB, err := libp2p.New(
		libp2p.Identity(keyB),
		libp2p.Transport(func() tpt.Transport { return trB }),
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
	)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { hA.Close(); hB.Close() })

	p := &benchPair{a: hA, b: hB, aID: idA}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := hB.Connect(ctx, peer.AddrInfo{ID: idA, Addrs: hA.Addrs()}); err != nil {
		tb.Fatalf("connect: %v", err)
	}
	return p
}

func (p *benchPair) startServer(tb testing.TB) {
	p.a.SetStreamHandler(echoID, func(s network.Stream) {
		defer s.Close()
		buf := make([]byte, 4096)
		for {
			n, err := s.Read(buf)
			if n > 0 {
				if _, werr := s.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	})
}

// benchThroughput pumps data over a single stream and reports MB/s.
func benchThroughput(b *testing.B, p *benchPair, chunk int) {
	// Register the drain handler before opening the stream so multistream
	// negotiation cannot race the handler registration.
	done := make(chan int64, 1)
	p.a.SetStreamHandler(discardID, func(s network.Stream) {
		defer s.Close()
		n, _ := io.Copy(io.Discard, s)
		done <- n
	})
	stream, err := p.b.NewStream(context.Background(), p.aID, discardID)
	if err != nil {
		b.Fatal(err)
	}
	defer stream.Close()

	buf := make([]byte, chunk)
	crand.Read(buf)
	b.SetBytes(int64(chunk))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := stream.Write(buf); err != nil {
			b.Fatal(err)
		}
	}
	// Close the write side so the server's io.Copy sees EOF, then wait for
	// the server to report how much it actually drained.
	_ = stream.CloseWrite()
	b.StopTimer()

	select {
	case got := <-done:
		if got != int64(b.N)*int64(chunk) {
			b.Fatalf("server received %d bytes, want %d", got, int64(b.N)*int64(chunk))
		}
	case <-time.After(60 * time.Second):
		b.Fatal("timeout waiting for server drain")
	}
}

// benchRTT measures single-byte ping-pong round trips and reports
// percentile distribution alongside the mean (ns/op).
func benchRTT(b *testing.B, p *benchPair, payload int) {
	p.startServer(b)
	stream, err := p.b.NewStream(context.Background(), p.aID, echoID)
	if err != nil {
		b.Fatal(err)
	}
	defer stream.Close()

	send := make([]byte, payload)
	recv := make([]byte, payload)
	samples := make([]time.Duration, 0, 1<<16)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start := time.Now()
		if _, err := stream.Write(send); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(stream, recv); err != nil {
			b.Fatal(err)
		}
		if !bytes.Equal(send, recv) {
			b.Fatal("echo mismatch")
		}
		samples = append(samples, time.Since(start))
	}
	b.StopTimer()

	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	pct := func(q float64) time.Duration {
		if len(samples) == 0 {
			return 0
		}
		idx := int(float64(len(samples)-1) * q)
		return samples[idx]
	}
	b.ReportMetric(float64(pct(0.50).Nanoseconds())/1e3, "p50-µs")
	b.ReportMetric(float64(pct(0.95).Nanoseconds())/1e3, "p95-µs")
	b.ReportMetric(float64(pct(0.99).Nanoseconds())/1e3, "p99-µs")
	b.ReportMetric(float64(payload), "payload-B")
}

// --- transports under test -----------------------------------------------

func BenchmarkScionThroughput256KiB(b *testing.B) {
	benchThroughput(b, newScionHosts(b), 256<<10)
}

func BenchmarkScionThroughput1MiB(b *testing.B) {
	benchThroughput(b, newScionHosts(b), 1<<20)
}

func BenchmarkScionRTT64B(b *testing.B) {
	benchRTT(b, newScionHosts(b), 64)
}

// newPlainHosts builds a host pair over a chosen built-in transport
// (quic-v1 or tcp) for baseline comparison.
func newPlainHosts(b *testing.B, listenAddr string) *benchPair {
	hA, err := libp2p.New(
		libp2p.ListenAddrStrings(listenAddr),
		libp2p.DisableRelay(),
	)
	if err != nil {
		b.Fatal(err)
	}
	hB, err := libp2p.New(
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
	)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { hA.Close(); hB.Close() })

	p := &benchPair{a: hA, b: hB, aID: hA.ID()}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := hB.Connect(ctx, peer.AddrInfo{ID: hA.ID(), Addrs: hA.Addrs()}); err != nil {
		b.Fatalf("connect: %v", err)
	}
	return p
}

func BenchmarkQuicV1Throughput1MiB(b *testing.B) {
	benchThroughput(b, newPlainHosts(b, "/ip4/127.0.0.1/udp/0/quic-v1"), 1<<20)
}

func BenchmarkQuicV1RTT64B(b *testing.B) {
	benchRTT(b, newPlainHosts(b, "/ip4/127.0.0.1/udp/0/quic-v1"), 64)
}

func BenchmarkTCPThroughput1MiB(b *testing.B) {
	benchThroughput(b, newPlainHosts(b, "/ip4/127.0.0.1/tcp/0"), 1<<20)
}

func BenchmarkTCPRTT64B(b *testing.B) {
	benchRTT(b, newPlainHosts(b, "/ip4/127.0.0.1/tcp/0"), 64)
}

// BenchmarkHTTPBaseline calibrates the machine with a plain net/http
// loopback round trip (reference point only).
func BenchmarkHTTPBaseline(b *testing.B) {
	srv := &http.Server{Addr: "127.0.0.1:0", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	client := &http.Client{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, err := client.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			b.Fatal(err)
		}
		resp.Body.Close()
	}
}

// benchThroughputParallel pumps data over n parallel streams on one
// connection; reports aggregate MB/s.
func benchThroughputParallel(b *testing.B, p *benchPair, chunk, streams int) {
	done := make(chan int64, streams)
	p.a.SetStreamHandler(discardID, func(s network.Stream) {
		defer s.Close()
		n, _ := io.Copy(io.Discard, s)
		done <- n
	})

	perStream := b.N / streams
	if perStream == 0 {
		perStream = 1
	}

	var wg sync.WaitGroup
	start := time.Now()
	b.ResetTimer()
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stream, err := p.b.NewStream(context.Background(), p.aID, discardID)
			if err != nil {
				b.Error(err)
				return
			}
			defer stream.Close()
			buf := make([]byte, chunk)
			crand.Read(buf)
			for j := 0; j < perStream; j++ {
				if _, err := stream.Write(buf); err != nil {
					b.Error(err)
					return
				}
			}
			_ = stream.CloseWrite()
		}()
	}
	wg.Wait()
	elapsed := time.Since(start)
	b.StopTimer()
	var total int64
	for i := 0; i < streams; i++ {
		total += <-done
	}
	b.ReportMetric(float64(total)/(1<<20)/elapsed.Seconds(), "MiB/s-aggregate")
}

func BenchmarkScionThroughput1MiB4Streams(b *testing.B) {
	benchThroughputParallel(b, newScionHosts(b), 1<<20, 4)
}
