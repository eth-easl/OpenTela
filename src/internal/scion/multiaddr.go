// Package scion implements a native libp2p transport that speaks QUIC over
// SCION (next-generation path-aware internet architecture).
//
// The transport runs QUIC v1 (RFC 9000) on top of scionproto/scion's snet
// socket API, which multiplexes SCION packets over a plain UDP underlay
// socket. No TUN device and no elevated privileges are required; the only
// host-side dependency is a reachable sciond (SCION daemon) for path
// resolution and topology information.
//
// Addresses are encoded as multiaddrs of the form:
//
//	/scion/<isd-as>/ip4/<host>/udp/<port>/scion-quic
//	/scion/<isd-as>/ip6/<host>/udp/<port>/scion-quic
//
// where <isd-as> is a SCION ISD-AS identifier such as 20-ffaa:0:1102.
// Peer identity and encryption are provided by the standard libp2p TLS
// security stack (same certificate chain as the built-in QUIC transport),
// so no additional WireGuard-style overlay is layered on top.
//
// The /scion multiaddr protocol uses an unregistered, experimental protocol
// code (see P_SCION). It is suitable for internal use; upstream it to the
// multiformats registry if this transport is ever published.
package scion

import (
	"fmt"
	"net"
	"strconv"

	"github.com/scionproto/scion/pkg/addr"
	"github.com/scionproto/scion/pkg/snet"

	ma "github.com/multiformats/go-multiaddr"
	mafmt "github.com/multiformats/go-multiaddr-fmt"
	manet "github.com/multiformats/go-multiaddr/net"
)

// P_SCION is the multiaddr protocol code for the SCION address family
// component /scion/<isd-as>.
//
// The code 0x5c10 is not registered in the multiformats/multiaddr registry
// (the highest registered code below the special-purpose range is 481). It is
// chosen to be unlikely to collide; if an official SCION code is ever
// assigned, migrate before interoperating with third-party implementations.
const P_SCION = 0x5c10

// P_SCION_QUIC is the tail protocol marking a SCION multiaddr as
// QUIC-on-SCION (our transport). Keeping a private tail protocol (instead
// of reusing /quic-v1) ensures the swarm's transport registry maps
// /quic-v1 exclusively to the built-in QUIC transport; our listen/dial
// addrs end in /scion-quic and are routed to this transport unambiguously.
const P_SCION_QUIC = 0x5c11

const (
	scionProtoName     = "scion"
	scionQuicProtoName = "scion-quic"
)

// ScionMultiaddrProtocol is the registered protocol descriptor for /scion.
var ScionMultiaddrProtocol = ma.Protocol{
	Name:       scionProtoName,
	Code:       P_SCION,
	VCode:      ma.CodeToVarint(P_SCION),
	Size:       -1, // variable length, length-prefixed
	Transcoder: iaTranscoder{},
}

// ScionQuicMultiaddrProtocol is the registered protocol descriptor for
// /scion-quic (no argument).
var ScionQuicMultiaddrProtocol = ma.Protocol{
	Name:  scionQuicProtoName,
	Code:  P_SCION_QUIC,
	VCode: ma.CodeToVarint(P_SCION_QUIC),
}

func init() {
	if err := ma.AddProtocol(ScionMultiaddrProtocol); err != nil {
		// A duplicate registration means this package was linked twice or
		// the code collided with another protocol; both are fatal
		// misconfigurations worth failing loudly on.
		panic(fmt.Sprintf("scion: registering multiaddr protocol: %v", err))
	}
	if err := ma.AddProtocol(ScionQuicMultiaddrProtocol); err != nil {
		panic(fmt.Sprintf("scion: registering scion-quic multiaddr protocol: %v", err))
	}
}

// iaTranscoder validates the textual form of ISD-AS identifiers carried by
// the /scion multiaddr protocol.
type iaTranscoder struct{}

func (iaTranscoder) StringToBytes(s string) ([]byte, error) {
	if _, err := addr.ParseIA(s); err != nil {
		return nil, fmt.Errorf("invalid SCION ISD-AS %q: %w", s, err)
	}
	return []byte(s), nil
}

func (iaTranscoder) BytesToString(b []byte) (string, error) {
	s := string(b)
	if _, err := addr.ParseIA(s); err != nil {
		return "", fmt.Errorf("invalid SCION ISD-AS %q: %w", s, err)
	}
	return s, nil
}

func (iaTranscoder) ValidateBytes(b []byte) error {
	_, err := addr.ParseIA(string(b))
	return err
}

// DialMatcher matches multiaddrs this transport can dial:
// /scion/<ia>/ip4|ip6/<host>/udp/<port>/scion-quic.
var DialMatcher = mafmt.And(
	mafmt.Base(P_SCION),
	mafmt.IP,
	mafmt.Base(ma.P_UDP),
	mafmt.Base(P_SCION_QUIC),
)

// ToScionMultiaddr converts a SCION UDP address into a
// /scion/<ia>/ip4|ip6/<host>/udp/<port>/scion-quic multiaddr. Path and
// underlay next-hop information is intentionally not encoded; dialing peers
// resolve fresh paths from the local SCION daemon.
func ToScionMultiaddr(a *snet.UDPAddr) (ma.Multiaddr, error) {
	if a == nil || a.Host == nil || a.Host.IP == nil {
		return nil, fmt.Errorf("scion: cannot convert nil address to multiaddr")
	}
	iaStr := a.IA.String()
	if _, err := addr.ParseIA(iaStr); err != nil {
		return nil, fmt.Errorf("scion: address has invalid ISD-AS: %w", err)
	}
	scionComp, err := ma.NewComponent(scionProtoName, iaStr)
	if err != nil {
		return nil, err
	}
	ipComp, err := manet.FromIP(a.Host.IP)
	if err != nil {
		return nil, err
	}
	udpComp, err := ma.NewComponent("udp", strconv.Itoa(a.Host.Port))
	if err != nil {
		return nil, err
	}
	return scionComp.Encapsulate(ipComp).Encapsulate(udpComp).Encapsulate(scionQuicMA()), nil
}

var scionQuicMAValue ma.Multiaddr

// scionQuicMA lazily builds (and caches) the /scion-quic tail component;
// it cannot be a package-level initializer because the protocol is only
// registered during init.
func scionQuicMA() ma.Multiaddr {
	if scionQuicMAValue == nil {
		scionQuicMAValue = ma.StringCast("/scion-quic")
	}
	return scionQuicMAValue
}

// FromScionMultiaddr extracts the SCION UDP address (ISD-AS, host, port)
// from a /scion multiaddr. Components after /udp (e.g. /scion-quic,
// /p2p/...) are ignored. Path and next-hop are left unset for the dialer to
// resolve.
func FromScionMultiaddr(maddr ma.Multiaddr) (*snet.UDPAddr, error) {
	var (
		iaVal  addr.IA
		hasIA  bool
		ipMA   ma.Multiaddr
		hasIP  bool
		udpMA  ma.Multiaddr
		hasUDP bool
	)
	for _, c := range maddr {
		switch c.Protocol().Code {
		case P_SCION:
			ia, err := addr.ParseIA(c.Value())
			if err != nil {
				return nil, fmt.Errorf("scion: invalid ISD-AS in multiaddr: %w", err)
			}
			iaVal, hasIA = ia, true
		case ma.P_IP4, ma.P_IP6:
			ipMA = ipMA.Encapsulate(&c)
			hasIP = true
		case ma.P_UDP:
			udpMA = udpMA.Encapsulate(&c)
			hasUDP = true
		default:
			// Tolerate trailing components (/scion-quic, /p2p/...) only after
			// the udp component; anything else is not ours to interpret.
			if !hasUDP {
				return nil, fmt.Errorf("scion: unexpected component %q in multiaddr %s",
					c.Protocol().Name, maddr)
			}
		}
	}
	if !hasIA {
		return nil, fmt.Errorf("scion: multiaddr %s missing /scion component", maddr)
	}
	if !hasIP {
		return nil, fmt.Errorf("scion: multiaddr %s missing host component", maddr)
	}
	if !hasUDP {
		return nil, fmt.Errorf("scion: multiaddr %s missing /udp component", maddr)
	}
	netAddr, err := manet.ToNetAddr(ipMA.Encapsulate(udpMA))
	if err != nil {
		return nil, err
	}
	udpAddr, ok := netAddr.(*net.UDPAddr)
	if !ok {
		return nil, fmt.Errorf("scion: multiaddr %s did not decode to UDP address", maddr)
	}
	return &snet.UDPAddr{IA: iaVal, Host: udpAddr}, nil
}

// IsValidScionMultiaddr reports whether maddr carries a /scion component.
func IsValidScionMultiaddr(maddr ma.Multiaddr) bool {
	_, err := maddr.ValueForProtocol(P_SCION)
	return err == nil
}

// localBindMultiaddr builds a listen multiaddr from an ISD-AS, local IP and
// port without requiring a full snet address.
func localBindMultiaddr(ia addr.IA, ip net.IP, port int) (ma.Multiaddr, error) {
	return ToScionMultiaddr(&snet.UDPAddr{
		IA:   ia,
		Host: &net.UDPAddr{IP: ip, Port: port},
	})
}
