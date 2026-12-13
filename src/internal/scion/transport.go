package scion

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/connmgr"
	ic "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	tpt "github.com/libp2p/go-libp2p/core/transport"
	p2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"

	"github.com/scionproto/scion/pkg/addr"
	"github.com/scionproto/scion/pkg/daemon"
	"github.com/scionproto/scion/pkg/snet"
	scionpath "github.com/scionproto/scion/pkg/snet/path"

	ma "github.com/multiformats/go-multiaddr"
	"github.com/quic-go/quic-go"

	"opentela/internal/common"
)

// Config configures a SCION transport instance.
type Config struct {
	// DaemonAddress is the sciond address. If set together with no explicit
	// Topology/Querier, the transport connects to the SCION daemon for
	// topology and path information.
	DaemonAddress string

	// LocalIA optionally overrides/pins the local ISD-AS. If empty, it is
	// discovered from the daemon (or taken from Topology in offline mode).
	LocalIA string

	// BindIP is the local IP to bind the SCION/UDP socket to. If empty, the
	// listen address' IP is used, falling back to an automatically detected
	// local address for dial-only transports.
	BindIP string

	// ListenPort is the UDP port to listen on. Port 0 picks a free port
	// inside the AS's directly-dispatched port range (default 31000-32767).
	ListenPort uint16

	// TopologyRefresh controls how often topology info is reloaded from the
	// daemon. Zero means daemon defaults.
	TopologyRefresh time.Duration

	// PathCacheTTL bounds how long daemon-resolved paths are reused.
	PathCacheTTL time.Duration

	// Topology and Querier allow running without sciond (tests, embedded
	// setups). When DaemonAddress is empty these are required.
	Topology snet.Topology
	Querier  snet.PathQuerier
}

// Transport is a libp2p transport that runs QUIC over SCION. It implements
// tpt.Transport and can be passed to libp2p.Transport either directly or
// via NewTransport.
type Transport struct {
	ctx    context.Context
	cancel context.CancelFunc

	privKey     ic.PrivKey
	localPeer   peer.ID
	identity    *p2ptls.Identity
	gater       connmgr.ConnectionGater
	rcmgr       network.ResourceManager
	closeDaemon func()

	network  *snet.SCIONNetwork
	topology snet.Topology
	querier  snet.PathQuerier
	localIA  addr.IA
	bindIP   net.IP
	cfgPort  uint16
	paths    *pathCache

	mx       sync.Mutex
	pconn    *snet.Conn
	qtrans   *quic.Transport
	listener *listener
	listenMA ma.Multiaddr
	closed   bool
}

var _ tpt.Transport = (*Transport)(nil)

// NewTransport builds a SCION transport from config. It either connects to
// sciond (cfg.DaemonAddress) or runs offline against cfg.Topology/cfg.Querier.
func NewTransport(cfg Config, key ic.PrivKey, gater connmgr.ConnectionGater, rcmgr network.ResourceManager) (*Transport, error) {
	if key == nil {
		return nil, errors.New("scion: private key required")
	}
	localPeer, err := peer.IDFromPrivateKey(key)
	if err != nil {
		return nil, err
	}
	identity, err := p2ptls.NewIdentity(key)
	if err != nil {
		return nil, err
	}
	if rcmgr == nil {
		rcmgr = &network.NullResourceManager{}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t := &Transport{
		ctx:       ctx,
		cancel:    cancel,
		privKey:   key,
		localPeer: localPeer,
		identity:  identity,
		gater:     gater,
		rcmgr:     rcmgr,
	}

	var topo snet.Topology
	var querier snet.PathQuerier
	var closeDaemon func()
	switch {
	case cfg.DaemonAddress != "":
		daemonConn, err := daemon.NewService(cfg.DaemonAddress).Connect(ctx)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("scion: connecting to daemon %s: %w", cfg.DaemonAddress, err)
		}
		reloader, err := daemon.NewReloadingTopology(ctx, daemonConn)
		if err != nil {
			daemonConn.Close()
			cancel()
			return nil, fmt.Errorf("scion: loading topology from daemon: %w", err)
		}
		topo = reloader.Topology()
		if cfg.TopologyRefresh > 0 {
			go reloader.Run(ctx, cfg.TopologyRefresh)
		}
		querier = daemon.Querier{Connector: daemonConn, IA: topo.LocalIA}
		closeDaemon = func() { daemonConn.Close() }
	case !cfg.Topology.LocalIA.IsZero():
		topo = cfg.Topology
		querier = cfg.Querier
	default:
		cancel()
		return nil, errors.New("scion: either DaemonAddress or an offline Topology is required")
	}

	if cfg.LocalIA != "" {
		ia, err := addr.ParseIA(cfg.LocalIA)
		if err != nil {
			cancel()
			return nil, fmt.Errorf("scion: invalid local ISD-AS %q: %w", cfg.LocalIA, err)
		}
		if !topo.LocalIA.IsZero() && !ia.Equal(topo.LocalIA) {
			cancel()
			return nil, fmt.Errorf("scion: configured ISD-AS %s does not match daemon ISD-AS %s", ia, topo.LocalIA)
		}
		topo.LocalIA = ia
	}
	t.localIA = topo.LocalIA
	t.topology = topo
	t.querier = querier
	t.cfgPort = cfg.ListenPort
	t.closeDaemon = closeDaemon
	t.paths = newPathCache(querier, t.localIA, cfg.PathCacheTTL)
	t.network = &snet.SCIONNetwork{
		Topology:    topo,
		SCMPHandler: quietSCMPHandler{onRevocation: t.paths.invalidate},
	}
	if cfg.BindIP != "" {
		ip := net.ParseIP(cfg.BindIP)
		if ip == nil || ip.IsUnspecified() {
			cancel()
			return nil, fmt.Errorf("scion: invalid bind IP %q", cfg.BindIP)
		}
		t.bindIP = ip
	}

	common.Logger.Infof("SCION transport initialized (local IA: %s, port range: %d-%d)",
		t.localIA, topo.PortRange.Start, topo.PortRange.End)
	return t, nil
}

// ListenMultiaddr returns the multiaddr the transport would listen on:
// /scion/<ia>/ip4|ip6/<bind-ip>/udp/<port>/quic-v1. Useful for wiring the
// listen address into libp2p host options before the host exists.
func (t *Transport) ListenMultiaddr() (ma.Multiaddr, error) {
	ip := t.bindIP
	if ip == nil {
		var err error
		ip, err = detectLocalIP()
		if err != nil {
			return nil, err
		}
	}
	return localBindMultiaddr(t.localIA, ip, int(t.cfgPort))
}

// detectLocalIP finds a local, non-loopback IPv4 address by opening a UDP
// connection toward a public address (no packets are sent).
func detectLocalIP() (net.IP, error) {
	c, err := net.Dial("udp4", "192.0.2.1:80") // TEST-NET, never routed
	if err != nil {
		return nil, fmt.Errorf("scion: detecting local IP: %w", err)
	}
	defer c.Close()
	ip := c.LocalAddr().(*net.UDPAddr).IP
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
		return nil, fmt.Errorf("scion: no usable local IP found (got %v)", ip)
	}
	return ip, nil
}

// Protocols returns the multiaddr protocol codes this transport handles.
func (t *Transport) Protocols() []int {
	return []int{P_SCION, P_SCION_QUIC}
}

// Proxy returns false; SCION is a native transport.
func (t *Transport) Proxy() bool {
	return false
}

// CanDial returns true if the multiaddr is a dialable SCION address.
func (t *Transport) CanDial(maddr ma.Multiaddr) bool {
	return DialMatcher.Matches(maddr)
}

// Dial dials a peer over SCION. The remote address' path is resolved from
// the local daemon at dial time.
func (t *Transport) Dial(ctx context.Context, raddr ma.Multiaddr, p peer.ID) (_c tpt.CapableConn, _err error) {
	remote, err := FromScionMultiaddr(raddr)
	if err != nil {
		return nil, err
	}

	scope, err := t.rcmgr.OpenConnection(network.DirOutbound, false, raddr)
	if err != nil {
		return nil, err
	}
	defer func() {
		if _err != nil {
			scope.Done()
		}
	}()
	if err := scope.SetPeer(p); err != nil {
		return nil, err
	}

	if !remote.IA.Equal(t.localIA) {
		path, err := t.paths.route(ctx, remote.IA)
		if err != nil {
			return nil, fmt.Errorf("scion: resolving path to %s: %w", remote.IA, err)
		}
		if path == nil {
			return nil, fmt.Errorf("scion: no path available to %s", remote.IA)
		}
		remote.Path = path.Dataplane()
		remote.NextHop = path.UnderlayNextHop()
	} else {
		// Intra-AS traffic needs no path segment, but snet requires a
		// non-nil (empty) dataplane path to serialize the packet.
		remote.Path = scionpath.Empty{}
	}

	tlsConf, keyCh := t.identity.ConfigForPeer(p)
	qtrans, pconn, err := t.ensureConn()
	if err != nil {
		return nil, err
	}
	qconn, err := qtrans.Dial(ctx, remote, tlsConf, quicClientConfig)
	if err != nil {
		return nil, err
	}
	defer func() {
		if _err != nil {
			_ = qconn.CloseWithError(1, "")
		}
	}()

	// The TLS handshake has completed at this point; the remote public key
	// must be available on the channel without blocking.
	var remotePubKey ic.PubKey
	select {
	case remotePubKey = <-keyCh:
	default:
	}
	if remotePubKey == nil {
		return nil, errors.New("scion: BUG: expected remote public key to be set")
	}

	localMA, err := ToScionMultiaddr(pconn.LocalAddr().(*snet.UDPAddr))
	if err != nil {
		return nil, err
	}
	c := &conn{
		quicConn:        qconn,
		transport:       t,
		scope:           scope,
		localPeer:       t.localPeer,
		localMultiaddr:  localMA,
		remotePeerID:    p,
		remotePubKey:    remotePubKey,
		remoteMultiaddr: raddr,
	}
	if t.gater != nil && !t.gater.InterceptSecured(network.DirOutbound, p, c) {
		return nil, fmt.Errorf("scion: secured connection gated")
	}
	return c, nil
}

// benignPacketConn wraps the snet connection handed to quic-go so that
// per-packet SCION validation errors (misaddressed or malformed packets,
// e.g. from scanners or stale peers) do not surface as read errors —
// quic-go treats any read error as fatal and permanently closes the
// transport, turning a single stray packet into a listener DoS.
type benignPacketConn struct {
	*snet.Conn
}

func (c benignPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.Conn.ReadFrom(b)
		if err != nil && !isFatalConnError(err) {
			// Sniff out snet's per-packet errors and keep reading.
			continue
		}
		return n, addr, err
	}
}

// isFatalConnError reports whether an error should terminate the QUIC
// transport (deadline, closed socket); everything else is treated as a
// per-packet anomaly worth swallowing.
func isFatalConnError(err error) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var neo net.Error
	if errors.As(err, &neo) && neo.Timeout() {
		return true
	}
	// Closed connections and genuine I/O failures are fatal; snet packet
	// validation errors carry no specific sentinel, so heuristically treat
	// errors mentioning packet validation as benign.
	msg := err.Error()
	for _, marker := range []string{
		"different host", "different IA", "unexpected path", "unexpected payload",
		"unable to parse", "packet", "SCMP",
	} {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	return true
}

// ensureConn lazily creates the shared SCION/UDP socket and quic.Transport.
// All dials and the listener multiplex over this single socket.
func (t *Transport) ensureConn() (*quic.Transport, *snet.Conn, error) {
	t.mx.Lock()
	defer t.mx.Unlock()
	if t.closed {
		return nil, nil, errors.New("scion: transport closed")
	}
	if t.qtrans != nil {
		return t.qtrans, t.pconn, nil
	}
	bindIP := t.bindIP
	if bindIP == nil {
		var err error
		bindIP, err = detectLocalIP()
		if err != nil {
			return nil, nil, err
		}
		t.bindIP = bindIP
	}
	bind := &net.UDPAddr{IP: bindIP, Port: int(t.cfgPort)}
	raw, err := t.network.OpenRaw(t.ctx, bind)
	if err != nil {
		return nil, nil, fmt.Errorf("scion: opening SCION socket on %s: %w", bind, err)
	}
	pconn, err := snet.NewCookedConn(raw, t.topology)
	if err != nil {
		raw.Close()
		return nil, nil, fmt.Errorf("scion: cooking SCION conn: %w", err)
	}
	t.pconn = pconn
	t.qtrans = &quic.Transport{Conn: benignPacketConn{Conn: pconn}}
	return t.qtrans, t.pconn, nil
}

// Listen starts listening on the given SCION multiaddr. Only a single
// listen address per transport is supported (one socket multiplexes all
// peers); calling Listen twice requires the listener to be closed first.
func (t *Transport) Listen(laddr ma.Multiaddr) (tpt.Listener, error) {
	saddr, err := FromScionMultiaddr(laddr)
	if err != nil {
		return nil, err
	}
	if !saddr.IA.Equal(t.localIA) {
		return nil, fmt.Errorf("scion: cannot listen on foreign ISD-AS %s (local: %s)",
			saddr.IA, t.localIA)
	}

	t.mx.Lock()
	if t.closed {
		t.mx.Unlock()
		return nil, errors.New("scion: transport closed")
	}
	if t.listener != nil {
		t.mx.Unlock()
		return nil, errors.New("scion: listener already active (single listen address supported)")
	}
	t.mx.Unlock()

	qtrans, pconn, err := t.ensureConn()
	if err != nil {
		return nil, err
	}
	tlsConf, _ := t.identity.ConfigForPeer("")
	qln, err := qtrans.Listen(tlsConf, quicServerConfig)
	if err != nil {
		return nil, fmt.Errorf("scion: listening QUIC/SCION: %w", err)
	}

	localMA, err := ToScionMultiaddr(pconn.LocalAddr().(*snet.UDPAddr))
	if err != nil {
		qln.Close()
		return nil, err
	}
	ln := &listener{
		qln:            qln,
		transport:      t,
		rcmgr:          t.rcmgr,
		localPeer:      t.localPeer,
		localMultiaddr: localMA,
	}
	t.mx.Lock()
	if t.listener != nil { // lost a race
		t.mx.Unlock()
		qln.Close()
		return nil, errors.New("scion: listener already active")
	}
	t.listener = ln
	t.listenMA = localMA
	t.mx.Unlock()

	common.Logger.Infof("SCION transport listening on %s", localMA)
	return ln, nil
}

// Close shuts down the transport, its socket and the daemon connection.
func (t *Transport) Close() error {
	t.mx.Lock()
	t.closed = true
	ln := t.listener
	qtrans := t.qtrans
	t.listener = nil
	t.mx.Unlock()

	var errs []error
	if ln != nil {
		if err := ln.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if qtrans != nil {
		if err := qtrans.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	t.cancel()
	if t.closeDaemon != nil {
		t.closeDaemon()
	}
	return errors.Join(errs...)
}

// String identifies the transport in logs.
func (t *Transport) String() string {
	return "SCION"
}

// quicClientConfig mirrors go-libp2p's QUIC client settings. Path MTU
// discovery is disabled: SCION adds per-path header overhead that makes
// quic-go's DPLPMTUD probe sizes misleading; packets stay at the QUIC
// minimum (1200 bytes) which fits every deployed SCION underlay MTU.
var quicClientConfig = &quic.Config{
	MaxIncomingStreams:         256,
	MaxIncomingUniStreams:      5,
	MaxStreamReceiveWindow:     10 * (1 << 20), // 10 MB
	MaxConnectionReceiveWindow: 15 * (1 << 20), // 15 MB
	KeepAlivePeriod:            15 * time.Second,
	Versions:                   []quic.Version{quic.Version1},
	EnableDatagrams:            true,
	DisablePathMTUDiscovery:    true,
}

// quicServerConfig is the server counterpart.
var quicServerConfig = quicClientConfig.Clone()
