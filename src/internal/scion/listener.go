package scion

import (
	"context"
	"errors"
	"net"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	tpt "github.com/libp2p/go-libp2p/core/transport"
	p2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"

	"github.com/scionproto/scion/pkg/snet"

	ma "github.com/multiformats/go-multiaddr"
	"github.com/quic-go/quic-go"
)

// listener wraps a quic.Listener bound to the SCION socket and adapts
// accepted connections into libp2p CapableConns.
type listener struct {
	qln            *quic.Listener
	transport      *Transport
	rcmgr          network.ResourceManager
	localPeer      peer.ID
	localMultiaddr ma.Multiaddr
}

var _ tpt.Listener = &listener{}

// Accept accepts new connections.
func (l *listener) Accept() (tpt.CapableConn, error) {
	for {
		qconn, err := l.qln.Accept(context.Background())
		if err != nil {
			return nil, err
		}
		c, err := l.wrapConn(qconn)
		if err != nil {
			_ = qconn.CloseWithError(quic.ApplicationErrorCode(network.ConnResourceLimitExceeded), "")
			continue
		}
		if l.transport.gater != nil {
			accepted := l.transport.gater.InterceptAccept(c)
			secured := l.transport.gater.InterceptSecured(network.DirInbound, c.remotePeerID, c)
			if !accepted || !secured {
				_ = c.closeWithError(quic.ApplicationErrorCode(network.ConnGated), "connection gated")
				continue
			}
		}
		return c, nil
	}
}

// wrapConn wraps a quic connection into a libp2p tpt.CapableConn. On
// failure the caller is responsible for closing the quic connection.
func (l *listener) wrapConn(qconn *quic.Conn) (*conn, error) {
	remoteAddr, ok := qconn.RemoteAddr().(*snet.UDPAddr)
	if !ok {
		return nil, errors.New("scion: remote address is not a SCION address")
	}
	remoteMA, err := ToScionMultiaddr(remoteAddr)
	if err != nil {
		return nil, err
	}

	connScope, err := l.rcmgr.OpenConnection(network.DirInbound, false, remoteMA)
	if err != nil {
		return nil, err
	}

	c, err := l.wrapConnWithScope(qconn, connScope, remoteMA)
	if err != nil {
		connScope.Done()
		return nil, err
	}
	return c, nil
}

func (l *listener) wrapConnWithScope(qconn *quic.Conn, connScope network.ConnManagementScope, remoteMA ma.Multiaddr) (*conn, error) {
	// The tls.Config used to establish the connection already verified the
	// peer's certificate chain (libp2p TLS). Re-extract the identity from
	// the negotiated certificate chain, mirroring go-libp2p's QUIC
	// listener.
	remotePubKey, err := p2ptls.PubKeyFromCertChain(qconn.ConnectionState().TLS.PeerCertificates)
	if err != nil {
		return nil, err
	}
	remotePeerID, err := peer.IDFromPublicKey(remotePubKey)
	if err != nil {
		return nil, err
	}
	if err := connScope.SetPeer(remotePeerID); err != nil {
		return nil, err
	}

	return &conn{
		quicConn:        qconn,
		transport:       l.transport,
		scope:           connScope,
		localPeer:       l.localPeer,
		localMultiaddr:  l.localMultiaddr,
		remoteMultiaddr: remoteMA,
		remotePeerID:    remotePeerID,
		remotePubKey:    remotePubKey,
	}, nil
}

// Close closes the listener. The shared socket stays open for dials; the
// transport is fully shut down via Transport.Close.
func (l *listener) Close() error {
	if err := l.qln.Close(); err != nil {
		return err
	}
	l.transport.mx.Lock()
	if l.transport.listener == l {
		l.transport.listener = nil
		l.transport.listenMA = nil
	}
	l.transport.mx.Unlock()
	return nil
}

// Addr returns the net.Addr of the listener (a *snet.UDPAddr).
func (l *listener) Addr() net.Addr {
	return l.qln.Addr()
}

// Multiaddr returns the listen multiaddr, e.g.
// /scion/20-ffaa:0:1102/ip4/192.0.2.10/udp/31001/scion-quic.
func (l *listener) Multiaddr() ma.Multiaddr {
	return l.localMultiaddr
}
