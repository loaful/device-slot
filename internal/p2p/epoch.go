package p2p

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"time"

	"github.com/quic-go/quic-go"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/tunnel"
)

// The single-layer QUIC carrier's epoch binding (v0.9.0 spec §5): the first
// ctl records carry a role-separated confirmation over the canonical
// (version, ticket digest, route, fence, attempt, role, path), MACed with a
// key exported from this TLS session. Raw exporter bytes never leave the
// process, so a confirmation cannot be spliced onto another connection.
const (
	epochExporterLabel       = "EXPORTER-device-slot-carrier"
	epochVersion        byte = 1
	epochMsgHello       byte = 1
	epochMsgAck         byte = 2
	epochRoleCaller     byte = 'c'
	epochRoleHost       byte = 'h'
	epochRoute               = "direct"
	epochMACSize             = sha256.Size
	epochMaxRecordBytes      = 256
)

// epochBinding is what both ends bind: the ticket, the lease generation, the
// attempt, and the path the Caller classified.
type epochBinding struct {
	digest  [32]byte
	fence   uint64
	attempt uint32
	path    tunnel.PathKind
}

func newEpochBinding(tk *tunnel.Ticket, attempt uint64, path tunnel.PathKind) epochBinding {
	return epochBinding{digest: tunnel.TicketDigest(tk), fence: tk.Fence, attempt: uint32(attempt), path: path}
}

func (b epochBinding) transcript(role byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("device-slot-epoch-hello\x00")
	buf.WriteString(lend.DirectALPN)
	buf.WriteByte(0)
	buf.WriteByte(epochVersion)
	buf.Write(b.digest[:])
	buf.WriteByte(byte(len(epochRoute)))
	buf.WriteString(epochRoute)
	_ = binary.Write(&buf, binary.BigEndian, b.fence)
	_ = binary.Write(&buf, binary.BigEndian, b.attempt)
	buf.WriteByte(role)
	buf.WriteByte(byte(len(b.path)))
	buf.WriteString(string(b.path))
	return buf.Bytes()
}

// epochKey exports the connection's binding key. A resumed session fails
// closed: its exporter would not be fresh to this attempt.
func epochKey(cs tls.ConnectionState, b epochBinding) ([]byte, error) {
	if cs.DidResume {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC session was resumed")
	}
	key, err := cs.ExportKeyingMaterial(epochExporterLabel, b.digest[:], 32)
	if err != nil {
		return nil, envelope.New(envelope.CodeApprovalBindingFailed, "direct QUIC exporter unavailable")
	}
	return key, nil
}

func epochMAC(key []byte, b epochBinding, role byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(b.transcript(role))
	return m.Sum(nil)
}

// encodeEpochMsg is [type][version][role][attempt u32][path len][path][mac].
func encodeEpochMsg(typ, role byte, b epochBinding, mac []byte) []byte {
	out := []byte{typ, epochVersion, role}
	out = binary.BigEndian.AppendUint32(out, b.attempt)
	out = append(out, byte(len(b.path)))
	out = append(out, b.path...)
	return append(out, mac...)
}

type epochMsg struct {
	typ, version, role byte
	attempt            uint32
	path               tunnel.PathKind
	mac                []byte
}

func decodeEpochMsg(raw []byte) (epochMsg, error) {
	bad := envelope.New(envelope.CodeApprovalBindingFailed, "malformed direct epoch confirmation")
	if len(raw) < 8 {
		return epochMsg{}, bad
	}
	m := epochMsg{typ: raw[0], version: raw[1], role: raw[2], attempt: binary.BigEndian.Uint32(raw[3:7])}
	pl := int(raw[7])
	if len(raw) != 8+pl+epochMACSize {
		return epochMsg{}, bad
	}
	m.path = tunnel.PathKind(raw[8 : 8+pl])
	m.mac = raw[8+pl:]
	return m, nil
}

func isDirectPathKind(p tunnel.PathKind) bool {
	switch p {
	case tunnel.PathDirectLAN, tunnel.PathDirectP2P, tunnel.PathTurnUDP:
		return true
	}
	return false
}

// peerEndedEpochStream reports whether err is the peer ending the epoch
// stream on this authenticated connection (a FIN or a RESET_STREAM it
// sent), as opposed to silence or a local deadline.
func peerEndedEpochStream(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var se *quic.StreamError
	return errors.As(err, &se) && se.Remote
}

// epochFailure is the fail-closed error for a confirmation that does not
// verify: never a relay fallback.
func epochFailure(what string) error {
	return envelope.New(envelope.CodeApprovalBindingFailed, "direct epoch confirmation rejected: %s", what)
}

// callerEpochHandshake opens the ctl stream, sends EpochHello and returns the
// ctl lane once the Host's EpochHelloAck verifies: only then is the
// candidate ready (v0.9.0 spec §5 readiness).
func callerEpochHandshake(ctx context.Context, qConn *quic.Conn, tk *tunnel.Ticket, attempt uint64, path tunnel.PathKind, guardCfg tunnel.FenceGuardConfig) (*tunnel.FramedLane, error) {
	b := newEpochBinding(tk, attempt, path)
	key, err := epochKey(qConn.ConnectionState().TLS, b)
	if err != nil {
		return nil, err
	}
	st, err := qConn.OpenStreamSync(ctx)
	if err != nil {
		return nil, sanitizeQUICError(err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = st.SetDeadline(time.Now()) })
	defer stop()
	lane := tunnel.NewFramedLane(tunnel.NewFenceGuard(newQUICStreamConn(st, qConn), guardCfg))
	if _, err := lane.Guard().Write([]byte{laneTagCtl}); err != nil {
		_ = lane.Close()
		return nil, err
	}
	if err := lane.WriteRecord(encodeEpochMsg(epochMsgHello, epochRoleCaller, b, epochMAC(key, b, epochRoleCaller))); err != nil {
		_ = lane.Close()
		return nil, err
	}
	raw, err := lane.ReadRecord(epochMaxRecordBytes)
	if err != nil {
		_ = lane.Close()
		if peerEndedEpochStream(err) {
			// The authenticated Host ended the exchange without an Ack: it
			// refused the binding (its close code may still be in flight).
			// Only silence is reachability (review S3-2).
			return nil, epochFailure("host ended the exchange without an ack")
		}
		return nil, err
	}
	m, err := decodeEpochMsg(raw)
	if err == nil {
		switch {
		case m.typ != epochMsgAck || m.version != epochVersion || m.role != epochRoleHost:
			err = epochFailure("unexpected message")
		case m.attempt != b.attempt || m.path != b.path:
			err = epochFailure("binding mismatch")
		case !hmac.Equal(m.mac, epochMAC(key, b, epochRoleHost)):
			err = epochFailure("bad MAC")
		}
	}
	if err != nil {
		_ = lane.Close()
		return nil, err
	}
	_ = st.SetDeadline(time.Time{})
	return lane, nil
}

// hostEpochHandshake accepts the ctl stream, verifies the Caller's
// EpochHello against this connection, and answers EpochHelloAck. It returns
// the path the Caller bound.
func hostEpochHandshake(ctx context.Context, qConn *quic.Conn, tk *tunnel.Ticket, attempt uint64, guardCfg tunnel.FenceGuardConfig) (*tunnel.FramedLane, tunnel.PathKind, error) {
	st, err := qConn.AcceptStream(ctx)
	if err != nil {
		return nil, "", sanitizeQUICError(err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = st.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = st.SetDeadline(time.Now()) })
	defer stop()
	lane := tunnel.NewFramedLane(tunnel.NewFenceGuard(newQUICStreamConn(st, qConn), guardCfg))
	fail := func(err error) (*tunnel.FramedLane, tunnel.PathKind, error) {
		_ = lane.Close()
		return nil, "", err
	}
	var tag [1]byte
	if _, err := lane.Guard().Read(tag[:]); err != nil {
		return fail(err)
	}
	if tag[0] != laneTagCtl {
		return fail(epochFailure("first stream is not the ctl lane"))
	}
	raw, err := lane.ReadRecord(epochMaxRecordBytes)
	if err != nil {
		return fail(err)
	}
	m, err := decodeEpochMsg(raw)
	if err != nil {
		return fail(err)
	}
	if m.typ != epochMsgHello || m.version != epochVersion || m.role != epochRoleCaller {
		return fail(epochFailure("unexpected message"))
	}
	if !isDirectPathKind(m.path) || uint64(m.attempt) != attempt {
		return fail(epochFailure("binding mismatch"))
	}
	b := newEpochBinding(tk, attempt, m.path)
	key, err := epochKey(qConn.ConnectionState().TLS, b)
	if err != nil {
		return fail(err)
	}
	if !hmac.Equal(m.mac, epochMAC(key, b, epochRoleCaller)) {
		return fail(epochFailure("bad MAC"))
	}
	if err := lane.WriteRecord(encodeEpochMsg(epochMsgAck, epochRoleHost, b, epochMAC(key, b, epochRoleHost))); err != nil {
		return fail(err)
	}
	_ = st.SetDeadline(time.Time{})
	return lane, m.path, nil
}
