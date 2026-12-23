package congestion

import (
	"github.com/quic-go/quic-go/internal/monotime"
	"github.com/quic-go/quic-go/internal/protocol"
)

// FixedWindow is for a path that already is a reliable, congestion-controlled
// byte stream: the wrapped algorithm keeps its books but no longer decides.
type FixedWindow struct {
	SendAlgorithm
	W protocol.ByteCount
}

func (f *FixedWindow) TimeUntilSend() monotime.Time             { return 0 }
func (f *FixedWindow) HasPacingBudget(monotime.Time) bool       { return true }
func (f *FixedWindow) CanSend(inFlight protocol.ByteCount) bool { return inFlight < f.W }
func (f *FixedWindow) GetCongestionWindow() protocol.ByteCount  { return f.W }
