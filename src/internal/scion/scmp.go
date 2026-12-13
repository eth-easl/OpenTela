package scion

import (
	"github.com/scionproto/scion/pkg/slayers"
	"github.com/scionproto/scion/pkg/snet"
)

// quietSCMPHandler swallows SCMP errors so they never surface as read errors
// on the QUIC-bearing snet connection (an error would permanently break the
// quic-go receive loop, cf. snet doc "Handlers that wish to ignore SCMP can
// just return nil"). Interface revocations additionally drop the path cache
// so the next dial fetches fresh paths.
type quietSCMPHandler struct {
	onRevocation func()
}

var _ snet.SCMPHandler = quietSCMPHandler{}

func (h quietSCMPHandler) Handle(pkt *snet.Packet) error {
	scmp, ok := pkt.Payload.(snet.SCMPPayload)
	if !ok {
		// Not SCMP (or unknown payload); ignore to keep the conn healthy.
		return nil
	}
	switch scmp.Type() {
	case slayers.SCMPTypeExternalInterfaceDown,
		slayers.SCMPTypeInternalConnectivityDown:
		if h.onRevocation != nil {
			h.onRevocation()
		}
	}
	return nil
}
