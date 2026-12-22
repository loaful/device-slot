package screen

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
)

const (
	syncChunkSize  = 64 * 1024 // AOSP ADB sync DATA packet maximum
	syncHeaderSize = 8
)

// classifyScreenDeviceError preserves already-typed envelope codes (such as
// slot_offline from transport_id pinning, preempted, or lease_expired) and
// maps ADB smart-socket offline/not-found/unauthorized FAIL responses to
// CodeSlotOffline instead of masking them as CodeInternal.
func classifyScreenDeviceError(op string, err error) error {
	if err == nil {
		return nil
	}
	var ae *envelope.Error
	if errors.As(err, &ae) {
		return envelope.New(ae.Code, "%s: %s", op, ae.Message)
	}
	if isADBOfflineError(err) {
		return envelope.New(envelope.CodeSlotOffline, "%s: %v", op, err)
	}
	return envelope.New(envelope.CodeInternal, "%s: %v", op, err)
}

func isADBOfflineError(err error) bool {
	var wf *adbproto.WireFailError
	if !errors.As(err, &wf) {
		return false
	}
	msg := strings.ToLower(strings.TrimSpace(wf.Message))
	switch {
	case msg == "device offline",
		strings.Contains(msg, "device offline"),
		msg == "closed",
		msg == "device not found",
		msg == "no devices/emulators found",
		strings.HasPrefix(msg, "device ") && strings.HasSuffix(msg, " not found"),
		strings.HasPrefix(msg, "device unauthorized"):
		return true
	default:
		return false
	}
}

// pushAndVerifyJar uploads the verified embedded scrcpy-server v5.0.1 jar via
// ADB `sync:` SEND, then reads it back via ADB `sync:` RECV and verifies its
// exact byte size and SHA-256 against PinnedJarSize and PinnedJarSHA256 before
// returning (v0.5.0 spec §3.2 step 3). Zero subprocesses are executed.
//
// mutated reports whether a `sync:` SEND stream was opened on the device and
// may have written bytes. When mutated is false, no device-side file was
// created so callers can retire the write-ahead journal without probing an
// unreachable device or falsely parking cleanup_pending.
func pushAndVerifyJar(ctx context.Context, bridge *adbbridge.HostBridge, jarPath string, jarBytes []byte) (bool, error) {
	if err := VerifyJarBytes(jarBytes); err != nil {
		return false, err
	}
	mutated, err := syncSendFile(ctx, bridge, jarPath, 0o644, jarBytes)
	if err != nil {
		return mutated, classifyScreenDeviceError("push scrcpy-server jar to "+jarPath, err)
	}
	digest := sha256.New()
	n, err := syncRecvFile(ctx, bridge, jarPath, PinnedJarSize, digest)
	if err != nil {
		return true, classifyScreenDeviceError("read back scrcpy-server jar from "+jarPath, err)
	}
	if err := verifyJarSizeAndDigest(n, digest.Sum(nil)); err != nil {
		return true, envelope.New(
			envelope.CodeInternal,
			"device read-back verification failed for %s: %v",
			jarPath, err,
		)
	}
	return true, nil
}

// verifyJarSizeAndDigest applies VerifyJarBytes' exact size and SHA-256
// checks to a streamed read-back so the jar never has to be buffered.
func verifyJarSizeAndDigest(size int64, sum []byte) error {
	if size != PinnedJarSize {
		return envelope.New(
			envelope.CodeInternal,
			"scrcpy-server jar size mismatch: got %d bytes, want %d",
			size, PinnedJarSize,
		)
	}
	got := hex.EncodeToString(sum)
	if got != PinnedJarSHA256 {
		return envelope.New(
			envelope.CodeInternal,
			"scrcpy-server jar SHA-256 mismatch: got %s, want %s",
			got, PinnedJarSHA256,
		)
	}
	return nil
}

// syncSendFile pushes data with one stream.Write per sync packet: SEND+spec in
// one write, DATA header+chunk in one write per chunk, and DONE appended to
// the final DATA packet. Every Write on a HostBridge stream pays the fence
// check plus one upstream syscall, so this halves both versus writing headers
// and payloads separately.
func syncSendFile(ctx context.Context, bridge *adbbridge.HostBridge, remotePath string, mode uint32, data []byte) (bool, error) {
	stream, err := bridge.OpenHostSync(ctx)
	if err != nil {
		return false, err
	}
	defer stream.Close()

	spec := fmt.Sprintf("%s,%d", remotePath, mode)
	sendPkt := make([]byte, 0, syncHeaderSize+len(spec))
	sendPkt = appendSyncHeader(sendPkt, "SEND", uint32(len(spec)))
	sendPkt = append(sendPkt, spec...)
	if _, err := stream.Write(sendPkt); err != nil {
		return true, err
	}

	buf := make([]byte, 0, syncHeaderSize+syncChunkSize+syncHeaderSize)
	for off := 0; off < len(data); off += syncChunkSize {
		end := min(off+syncChunkSize, len(data))
		chunk := data[off:end]
		pkt := appendSyncHeader(buf[:0], "DATA", uint32(len(chunk)))
		pkt = append(pkt, chunk...)
		if end == len(data) {
			pkt = appendSyncHeader(pkt, "DONE", uint32(time.Now().Unix()))
		}
		if _, err := stream.Write(pkt); err != nil {
			return true, err
		}
	}
	if len(data) == 0 {
		if _, err := stream.Write(appendSyncHeader(buf[:0], "DONE", uint32(time.Now().Unix()))); err != nil {
			return true, err
		}
	}

	var resp [syncHeaderSize]byte
	if _, err := io.ReadFull(stream, resp[:]); err != nil {
		return true, fmt.Errorf("read sync SEND status: %w", err)
	}
	cmd := string(resp[:4])
	arg := binary.LittleEndian.Uint32(resp[4:])
	switch cmd {
	case "OKAY":
		_ = writeSyncHeader(stream, "QUIT", 0)
		return true, nil
	case "FAIL":
		msg := make([]byte, minUint32(arg, 4096))
		_, _ = io.ReadFull(stream, msg)
		return true, fmt.Errorf("adb sync SEND failed: %s", string(msg))
	default:
		return true, fmt.Errorf("unexpected adb sync SEND response %q", cmd)
	}
}

// syncRecvFile streams remotePath into dst through one reusable chunk buffer
// and returns the byte count. It fails once the file would exceed maxBytes
// plus 4 KiB slack, so a hostile or wrong file cannot grow without bound.
func syncRecvFile(ctx context.Context, bridge *adbbridge.HostBridge, remotePath string, maxBytes int, dst io.Writer) (int64, error) {
	stream, err := bridge.OpenHostSync(ctx)
	if err != nil {
		return 0, err
	}
	defer stream.Close()

	recvPkt := make([]byte, 0, syncHeaderSize+len(remotePath))
	recvPkt = appendSyncHeader(recvPkt, "RECV", uint32(len(remotePath)))
	recvPkt = append(recvPkt, remotePath...)
	if _, err := stream.Write(recvPkt); err != nil {
		return 0, err
	}

	var (
		total int64
		hdr   [syncHeaderSize]byte
		buf   = make([]byte, syncChunkSize)
	)
	for {
		if _, err := io.ReadFull(stream, hdr[:]); err != nil {
			return total, fmt.Errorf("read sync RECV packet header: %w", err)
		}
		cmd := string(hdr[:4])
		arg := binary.LittleEndian.Uint32(hdr[4:])
		switch cmd {
		case "DATA":
			if int64(arg) > syncChunkSize*2 || total+int64(arg) > int64(maxBytes)+4096 {
				return total, fmt.Errorf("sync RECV size %d exceeds expected jar bound %d", total+int64(arg), maxBytes)
			}
			for remaining := int(arg); remaining > 0; {
				n := min(remaining, len(buf))
				if _, err := io.ReadFull(stream, buf[:n]); err != nil {
					return total, fmt.Errorf("read sync RECV data: %w", err)
				}
				if _, err := dst.Write(buf[:n]); err != nil {
					return total, err
				}
				total += int64(n)
				remaining -= n
			}
		case "DONE":
			_ = writeSyncHeader(stream, "QUIT", 0)
			return total, nil
		case "FAIL":
			msg := make([]byte, minUint32(arg, 4096))
			_, _ = io.ReadFull(stream, msg)
			return total, fmt.Errorf("adb sync RECV failed: %s", string(msg))
		default:
			return total, fmt.Errorf("unexpected adb sync RECV packet %q", cmd)
		}
	}
}

func appendSyncHeader(dst []byte, cmd string, arg uint32) []byte {
	dst = append(dst, cmd[:4]...)
	return binary.LittleEndian.AppendUint32(dst, arg)
}

func writeSyncHeader(w io.Writer, cmd string, arg uint32) error {
	var hdr [syncHeaderSize]byte
	copy(hdr[:4], cmd)
	binary.LittleEndian.PutUint32(hdr[4:], arg)
	_, err := w.Write(hdr[:])
	return err
}

func minUint32(a, b uint32) uint32 {
	if a < b {
		return a
	}
	return b
}
