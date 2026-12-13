// scionbench measures real-path bandwidth and latency between OpenTela
// nodes using the production libp2p stack, optionally through a circuit
// relay (the standard deployment for nodes behind NAT/firewall, e.g. Euler
// login nodes).
//
// Modes:
//
//	scionbench p2p-server --relay <relay-addr> [--listen <ma>]
//	    Starts a libp2p host with echo/discard benchmark protocols. If
//	    --relay is given, reserves a circuit and prints its multiaddr. If
//	    --listen is given, also listens directly on that address.
//
//	scionbench p2p-client --remote <multiaddr> [--mode rtt|throughput|both]
//	                        [--relay <addr>] [--seconds N] [--mib N] [--chunk-B N]
//	    Connects to the remote (direct or /p2p-circuit multiaddr) and runs
//	    the benchmarks, printing a JSON result object.
package main

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/scionproto/scion/pkg/addr"
	"github.com/scionproto/scion/pkg/snet"
	scionpath "github.com/scionproto/scion/pkg/snet/path"

	tpt "github.com/libp2p/go-libp2p/core/transport"

	"opentela/internal/scion"

	"github.com/libp2p/go-libp2p"
	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	relayclient "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/client"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	ma "github.com/multiformats/go-multiaddr"
)

const (
	echoProto    protocol.ID = "/scionbench/echo/1.0"
	discardProto protocol.ID = "/scionbench/discard/1.0"
	sourceProto  protocol.ID = "/scionbench/source/1.0"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: scionbench <p2p-server|p2p-client|scion> [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "p2p-server":
		runServer(os.Args[2:])
	case "p2p-client":
		runClient(os.Args[2:])
	case "scion-server":
		runScionServer(os.Args[2:])
	case "scion-client":
		runScionClient(os.Args[2:])
	default:
		fmt.Fprintln(os.Stderr, "unknown mode", os.Args[1])
		os.Exit(2)
	}
}

func newHost(extra ...libp2p.Option) (host.Host, error) {
	opts := append([]libp2p.Option{
		libp2p.EnableRelay(),
		libp2p.DisableMetrics(),
	}, extra...)
	return libp2p.New(opts...)
}

func parsePeerAddr(addr string) (peer.AddrInfo, error) {
	maddr, err := ma.NewMultiaddr(strings.TrimSpace(addr))
	if err != nil {
		return peer.AddrInfo{}, err
	}
	info, err := peer.AddrInfoFromP2pAddr(maddr)
	if err != nil {
		return peer.AddrInfo{}, err
	}
	return *info, nil
}

// peerIDFromAddr connects the dots for addresses without /p2p component:
// the caller must supply the ID separately.
func baseMultiaddr(addr string) (ma.Multiaddr, error) {
	return ma.NewMultiaddr(strings.TrimSpace(addr))
}

func runServer(args []string) {
	fs := flag.NewFlagSet("p2p-server", flag.ExitOnError)
	relayAddr := fs.String("relay", "", "relay multiaddr (no /p2p needed), e.g. /ip4/1.2.3.4/tcp/43905")
	listen := fs.String("listen", "", "optional direct listen multiaddr, e.g. /ip4/0.0.0.0/tcp/43123")
	relayService := fs.Bool("relay-service", false, "run a circuit relay service on this host")
	_ = fs.Parse(args)

	var opts []libp2p.Option
	if *listen != "" {
		opts = append(opts, libp2p.ListenAddrStrings(*listen))
	}
	if *relayService {
		// Infinite limits: benchmark traffic, no per-circuit caps. The
		// circuit relay service only starts once the host considers itself
		// publicly reachable; force it for this bench tool.
		opts = append(opts,
			libp2p.ForceReachabilityPublic(),
			libp2p.EnableRelayService(
				relayv2.WithInfiniteLimits(),
			),
		)
	}
	h, err := newHost(opts...)
	if err != nil {
		fatal(err)
	}
	defer h.Close()

	h.SetStreamHandler(echoProto, func(s network.Stream) {
		defer s.Close()
		buf := make([]byte, 8192)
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
	var received atomic.Int64
	h.SetStreamHandler(discardProto, func(s network.Stream) {
		defer s.Close()
		n, _ := io.Copy(io.Discard, s)
		received.Add(n)
	})
	// source: server-side sender for download-direction benchmarks.
	h.SetStreamHandler(sourceProto, func(s network.Stream) {
		defer s.Close()
		buf := make([]byte, 256<<10)
		for {
			if _, err := s.Write(buf); err != nil {
				return
			}
		}
	})

	out := map[string]any{
		"peer_id": h.ID().String(),
		"addrs":   addrStrings(h.Addrs()),
	}

	// Reserve with a lifetime ctx: circuit reservations must outlive the
	// initial handshake (they are periodically renewed in the background).
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if *relayAddr != "" {
		rinfo, err := parsePeerAddr(*relayAddr)
		if err != nil {
			// tolerate addresses without /p2p component: connect and learn ID
			base, berr := baseMultiaddr(*relayAddr)
			if berr != nil {
				fatal(err)
			}
			rinfo.ID = ""
			rinfo.Addrs = []ma.Multiaddr{base}
		}
		if rinfo.ID == "" {
			// connect to learn the relay's peer ID
			if err := h.Connect(ctx, peer.AddrInfo{Addrs: rinfo.Addrs}); err != nil {
				fatal(fmt.Errorf("connecting to relay: %w", err))
			}
			for _, p := range h.Network().Peers() {
				rinfo.ID = p
			}
		}
		if err := h.Connect(ctx, rinfo); err != nil {
			fatal(fmt.Errorf("connecting to relay: %w", err))
		}
		if _, err := relayclient.Reserve(ctx, h, rinfo); err != nil {
			fatal(fmt.Errorf("reserving circuit on relay: %w", err))
		}
		relayMa := rinfo.Addrs[0]
		if idcomp, err := ma.NewComponent("p2p", rinfo.ID.String()); err == nil {
			relayMa = relayMa.Encapsulate(idcomp)
		}
		circuit, err := ma.NewMultiaddr("/p2p-circuit")
		if err != nil {
			fatal(err)
		}
		self, err := ma.NewComponent("p2p", h.ID().String())
		if err != nil {
			fatal(err)
		}
		out["circuit_addr"] = relayMa.Encapsulate(circuit).Encapsulate(self).String()
		out["relay_peer_id"] = rinfo.ID.String()
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	fmt.Fprintln(os.Stderr, "server ready, waiting for benchmarks (ctrl-c to stop)")

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	fmt.Fprintln(os.Stderr, "server done, total discarded bytes:", received.Load())
}

func addrStrings(ms []ma.Multiaddr) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.String())
	}
	return out
}

func runClient(args []string) {
	fs := flag.NewFlagSet("p2p-client", flag.ExitOnError)
	remote := fs.String("remote", "", "remote multiaddr (direct or /p2p-circuit)")
	mode := fs.String("mode", "both", "rtt | throughput | both")
	direction := fs.String("direction", "up", "throughput direction: up (client writes) | down (server writes) | both")
	seconds := fs.Float64("seconds", 10, "RTT sample duration")
	mib := fs.Float64("mib", 100, "total MiB for throughput")
	chunkB := fs.Int("chunk-B", 256<<10, "write chunk size")
	payload := fs.Int("rtt-payload-B", 64, "RTT payload size")
	_ = fs.Parse(args)

	if *remote == "" {
		fatal(fmt.Errorf("--remote required"))
	}
	h, err := newHost()
	if err != nil {
		fatal(err)
	}
	defer h.Close()

	raddr, err := ma.NewMultiaddr(strings.TrimSpace(*remote))
	if err != nil {
		fatal(err)
	}
	rinfoPtr, err := peer.AddrInfoFromP2pAddr(raddr)
	if err != nil {
		fatal(err)
	}
	rinfo := *rinfoPtr
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := h.Connect(ctx, rinfo); err != nil {
		fatal(fmt.Errorf("connect %s: %w", raddr, err))
	}
	// Record transport used for the connection.
	transport := "direct"
	if raddr.String() == "" {
		transport = "?"
	}
	for _, c := range h.Network().ConnsToPeer(rinfo.ID) {
		transport = c.RemoteMultiaddr().String()
	}

	result := map[string]any{
		"remote":    raddr.String(),
		"transport": transport,
	}

	if *mode == "rtt" || *mode == "both" {
		samples, err := runRTT(h, rinfo.ID, *payload, *seconds)
		if err != nil {
			fatal(err)
		}
		result["rtt"] = samples
	}
	if *mode == "throughput" || *mode == "both" {
		switch *direction {
		case "up":
			tp, err := runThroughput(h, rinfo.ID, *mib, *chunkB)
			if err != nil {
				fatal(err)
			}
			result["throughput_up"] = tp
		case "down":
			tp, err := runThroughputDown(h, rinfo.ID, *mib)
			if err != nil {
				fatal(err)
			}
			result["throughput_down"] = tp
		case "both":
			up, err := runThroughput(h, rinfo.ID, *mib, *chunkB)
			if err != nil {
				fatal(err)
			}
			result["throughput_up"] = up
			down, err := runThroughputDown(h, rinfo.ID, *mib)
			if err != nil {
				fatal(err)
			}
			result["throughput_down"] = down
		default:
			fatal(fmt.Errorf("unknown direction %q", *direction))
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
}

func runRTT(h host.Host, target peer.ID, payloadB int, seconds float64) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds*float64(time.Second))+30*time.Second)
	defer cancel()
	s, err := h.NewStream(ctx, target, echoProto)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	// Generous stream deadline: it must cover connection setup (identify,
	// TLS, multistream over a possibly loaded relay), while sampling stops
	// on wall-clock below.
	if err := s.SetDeadline(time.Now().Add(time.Duration(seconds*float64(time.Second)) + 30*time.Second)); err != nil {
		return nil, err
	}

	send := make([]byte, payloadB)
	recv := make([]byte, payloadB)
	var samples []time.Duration
	deadline := time.Now().Add(time.Duration(seconds * float64(time.Second)))
	for time.Now().Before(deadline) {
		start := time.Now()
		if _, err := s.Write(send); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(s, recv); err != nil {
			return nil, err
		}
		samples = append(samples, time.Since(start))
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	pct := func(q float64) float64 {
		if len(samples) == 0 {
			return 0
		}
		return float64(samples[int(float64(len(samples)-1)*q)].Nanoseconds()) / 1e3
	}
	return map[string]any{
		"samples":   len(samples),
		"payload_B": payloadB,
		"p50_us":    pct(0.50),
		"p95_us":    pct(0.95),
		"p99_us":    pct(0.99),
		"mean_us":   float64(sum(samples)) / float64(len(samples)) / 1e3,
	}, nil
}

func sum(ds []time.Duration) time.Duration {
	var t time.Duration
	for _, d := range ds {
		t += d
	}
	return t
}

func runThroughput(h host.Host, target peer.ID, mib float64, chunkB int) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	total := int64(mib * (1 << 20))
	s, err := h.NewStream(ctx, target, discardProto)
	if err != nil {
		return nil, err
	}
	defer s.Close()

	buf := make([]byte, chunkB)
	crand.Read(buf)
	start := time.Now()
	var written int64
	for written < total {
		n, err := s.Write(buf)
		written += int64(n)
		if err != nil {
			return nil, err
		}
	}
	elapsed := time.Since(start)
	// Close write side so the server drains; throughput measured up to here.
	_ = s.CloseWrite()
	return map[string]any{
		"mib":       mib,
		"chunk_B":   chunkB,
		"seconds":   elapsed.Seconds(),
		"mb_per_s":  float64(written) / (1 << 20) / elapsed.Seconds(),
		"written_B": written,
	}, nil
}

// runThroughputDown measures the download direction: the remote source
// protocol writes until the client has read mib total bytes.
func runThroughputDown(h host.Host, target peer.ID, mib float64) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s, err := h.NewStream(ctx, target, sourceProto)
	if err != nil {
		return nil, err
	}
	defer s.Close()

	total := int64(mib * (1 << 20))
	var read int64
	buf := make([]byte, 256<<10)
	start := time.Now()
	for read < total {
		n, err := s.Read(buf)
		read += int64(n)
		if err != nil {
			return nil, err
		}
	}
	elapsed := time.Since(start)
	return map[string]any{
		"mib":      mib,
		"seconds":  elapsed.Seconds(),
		"mb_per_s": float64(read) / (1 << 20) / elapsed.Seconds(),
		"read_B":   read,
	}, nil
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// --- SCION transport mode (offline topology, real internet underlay) ------
//
// Runs the native QUIC-over-SCION transport between two endpoints without
// SCION infrastructure: fake ISD-AS numbers, empty dataplane paths, and a
// stub querier whose underlay next hop is the peer's real public address.
// SCION headers, the snet data plane and QUIC are fully real — measuring
// the transport's cost on a real WAN path.

const (
	scionServerIA = "1-ff00:0:1"
	scionClientIA = "1-ff00:0:2"
)

// named handlers shared by p2p and scion modes
func echoHandler(s network.Stream) {
	defer s.Close()
	buf := make([]byte, 8192)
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
}

func discardHandler(s network.Stream) {
	defer s.Close()
	_, _ = io.Copy(io.Discard, s)
}

func sourceHandler(s network.Stream) {
	defer s.Close()
	buf := make([]byte, 256<<10)
	for {
		if _, err := s.Write(buf); err != nil {
			return
		}
	}
}

type staticQuerier struct{ next *net.UDPAddr }

func (q staticQuerier) Query(_ context.Context, _ addr.IA) ([]snet.Path, error) {
	if q.next == nil {
		return nil, nil
	}
	return []snet.Path{staticPath(q)}, nil
}

type staticPath struct{ next *net.UDPAddr }

func (p staticPath) UnderlayNextHop() *net.UDPAddr { return p.next }
func (p staticPath) Dataplane() snet.DataplanePath { return scionpath.Empty{} }
func (p staticPath) Source() addr.IA               { return 0 }
func (p staticPath) Destination() addr.IA          { return 0 }
func (p staticPath) Metadata() *snet.PathMetadata  { return nil }

// scionMA builds /scion/<ia>/ip4/<inner>/udp/<port>/scion-quic. inner is the
// address carried inside SCION packets; the underlay next hop (outer) comes
// from the stub querier and may differ (1:1 cloud NAT case).
func scionMA(iaStr, innerIP string, port int) (ma.Multiaddr, error) {
	ia, err := addr.ParseIA(iaStr)
	if err != nil {
		return nil, err
	}
	return scion.ToScionMultiaddr(&snet.UDPAddr{
		IA:   ia,
		Host: &net.UDPAddr{IP: net.ParseIP(innerIP), Port: port},
	})
}

func runScionServer(args []string) {
	fs := flag.NewFlagSet("scion-server", flag.ExitOnError)
	bindIP := fs.String("bind-ip", "", "local IP to bind (required, e.g. 10.0.0.132)")
	port := fs.Int("port", 59830, "UDP port")
	iaStr := fs.String("ia", scionServerIA, "fake local ISD-AS")
	daemon := fs.String("daemon", "", "real sciond address (e.g. 127.0.0.1:30255); overrides fake topology")
	_ = fs.Parse(args)
	if *bindIP == "" {
		fatal(errors.New("--bind-ip required"))
	}

	listenMA, err := scionMA(*iaStr, *bindIP, *port)
	if err != nil {
		fatal(err)
	}
	ia, err := addr.ParseIA(*iaStr)
	if err != nil {
		fatal(err)
	}
	srvKey, _, err := ic.GenerateEd25519Key(nil)
	if err != nil {
		fatal(err)
	}
	scionCfg := scion.Config{
		Topology: snet.Topology{
			LocalIA:   ia,
			PortRange: snet.TopologyPortRange{Start: 1024, End: 65535},
		},
		Querier:    staticQuerier{}, // server never dials cross-AS here
		BindIP:     *bindIP,
		ListenPort: uint16(*port),
	}
	if *daemon != "" {
		scionCfg.DaemonAddress = *daemon
	}
	tr, err := scion.NewTransport(scionCfg, srvKey, nil, nil)
	if err != nil {
		fatal(err)
	}
	h, err := libp2p.New(
		libp2p.Identity(srvKey),
		libp2p.Transport(func() tpt.Transport { return tr }),
		libp2p.ListenAddrStrings(listenMA.String()),
		libp2p.DisableRelay(),
	)
	if err != nil {
		fatal(err)
	}
	h.SetStreamHandler(echoProto, echoHandler)
	h.SetStreamHandler(discardProto, discardHandler)
	h.SetStreamHandler(sourceProto, sourceHandler)

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"peer_id": h.ID().String(),
		"listen":  listenMA.String(),
		"bind":    *bindIP,
		"port":    *port,
	})
	fmt.Fprintln(os.Stderr, "scion server ready (ctrl-c to stop)")
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	h.Close()
}

func runScionClient(args []string) {
	fs := flag.NewFlagSet("scion-client", flag.ExitOnError)
	bindIP := fs.String("bind-ip", "", "local IP to bind (required, e.g. this host's primary IP)")
	innerIP := fs.String("inner-ip", "", "address inside SCION packets = server bind IP")
	outerHost := fs.String("outer", "", "underlay next hop host:port (server public ip:port)")
	serverPeer := fs.String("server-peer", "", "server peer ID (from scion-server output)")
	daemon := fs.String("daemon", "", "real sciond address (e.g. 127.0.0.1:30255); overrides fake querier")
	iaStr := fs.String("ia", scionClientIA, "fake local ISD-AS")
	serverIA := fs.String("server-ia", scionServerIA, "server ISD-AS")
	port := fs.Int("port", 59830, "server UDP port")
	mode := fs.String("mode", "both", "rtt | throughput | both")
	direction := fs.String("direction", "both", "up | down | both")
	seconds := fs.Float64("seconds", 10, "RTT sample duration")
	mib := fs.Float64("mib", 50, "MiB for throughput")
	chunkB := fs.Int("chunk-B", 256<<10, "write chunk size")
	_ = fs.Parse(args)
	if *bindIP == "" || *innerIP == "" || *outerHost == "" || *serverPeer == "" {
		fatal(errors.New("--bind-ip, --inner-ip, --outer and --server-peer are required"))
	}
	outer, err := net.ResolveUDPAddr("udp4", *outerHost)
	if err != nil {
		fatal(err)
	}

	cliKey, _, err := ic.GenerateEd25519Key(nil)
	if err != nil {
		fatal(err)
	}
	scionCfg := scion.Config{
		Topology: snet.Topology{
			LocalIA:   mustIA(*iaStr),
			PortRange: snet.TopologyPortRange{Start: 1024, End: 65535},
		},
		Querier: staticQuerier{next: outer},
		BindIP:  *bindIP,
	}
	if *daemon != "" {
		scionCfg.DaemonAddress = *daemon
	}
	tr, err := scion.NewTransport(scionCfg, cliKey, nil, nil)
	if err != nil {
		fatal(err)
	}
	h, err := libp2p.New(
		libp2p.Identity(cliKey),
		libp2p.Transport(func() tpt.Transport { return tr }),
		libp2p.NoListenAddrs,
		libp2p.DisableRelay(),
	)
	if err != nil {
		fatal(err)
	}
	remoteMA, err := scionMA(*serverIA, *innerIP, *port)
	if err != nil {
		fatal(err)
	}
	pid, err := scionConnect(h, remoteMA, *serverPeer)
	if err != nil {
		fatal(err)
	}
	result := map[string]any{"remote": remoteMA.String()}
	if *mode == "rtt" || *mode == "both" {
		rttRes, err := runRTT(h, pid, 64, *seconds)
		if err != nil {
			fatal(err)
		}
		result["rtt"] = rttRes
	}
	if *mode == "throughput" || *mode == "both" {
		if *direction == "up" || *direction == "both" {
			up, err := runThroughput(h, pid, *mib, *chunkB)
			if err != nil {
				fatal(err)
			}
			result["throughput_up"] = up
		}
		if *direction == "down" || *direction == "both" {
			down, err := runThroughputDown(h, pid, *mib)
			if err != nil {
				fatal(err)
			}
			result["throughput_down"] = down
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
}

func mustIA(s string) addr.IA {
	ia, err := addr.ParseIA(s)
	if err != nil {
		fatal(err)
	}
	return ia
}

// scionConnect resolves the server peer and establishes the connection.
func scionConnect(h host.Host, remoteMA ma.Multiaddr, serverPeerID string) (peer.ID, error) {
	pid, err := peer.Decode(serverPeerID)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	info := peer.AddrInfo{ID: pid, Addrs: []ma.Multiaddr{remoteMA}}
	if err := h.Connect(ctx, info); err != nil {
		return "", err
	}
	return pid, nil
}
