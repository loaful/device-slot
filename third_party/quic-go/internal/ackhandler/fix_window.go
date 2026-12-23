package ackhandler

import (
	"github.com/quic-go/quic-go/internal/congestion"
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// PathChanged starts over on a new path below the connection. The probe backoff
// belongs to the old path: kept, one lost round of ACKs costs seconds. With
// window > 0 the path has congestion control of its own.
func (h *sentPacketHandler) PathChanged(now monotime.Time, size, window protocol.ByteCount) {
	h.ptoCount = 0
	h.MigratedPath(now, size, false)
	if window > 0 {
		h.congestion = &congestion.FixedWindow{SendAlgorithm: h.congestion, W: window}
	}
}
