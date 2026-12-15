package tunnel

// RecordLane is an ordered, authenticated record lane a carrier hands to a
// Session: the relay ctl lane is an EncryptedConn, the direct ctl lane a
// framed QUIC stream behind a FenceGuard (v0.9.0 spec §5).
type RecordLane interface {
	ReadRecord(maxBytes int) ([]byte, error)
	WriteRecord(payload []byte) error
	Close() error
	// SetHooks reports each sent and each authenticated received record.
	SetHooks(onTX func(counter uint64), onAuthRX func(counter uint64, payloadLen int))
	TxBytes() uint64
	RxBytes() uint64
	TxFrames() uint64
	RxFrames() uint64
	// WSCloseCode is the WebSocket close code that ended the lane, or 0.
	WSCloseCode() int
}

var _ RecordLane = (*EncryptedConn)(nil)

// nopLane stands in for the data lane of a carrier whose streams ride their
// own DataMux.
type nopLane struct{}

func (nopLane) ReadRecord(int) ([]byte, error)           { return nil, errLaneAbsent }
func (nopLane) WriteRecord([]byte) error                 { return errLaneAbsent }
func (nopLane) Close() error                             { return nil }
func (nopLane) SetHooks(func(uint64), func(uint64, int)) {}
func (nopLane) TxBytes() uint64                          { return 0 }
func (nopLane) RxBytes() uint64                          { return 0 }
func (nopLane) TxFrames() uint64                         { return 0 }
func (nopLane) RxFrames() uint64                         { return 0 }
func (nopLane) WSCloseCode() int                         { return 0 }

var errLaneAbsent = errorString("tunnel: carrier has no data record lane")

type errorString string

func (e errorString) Error() string { return string(e) }
