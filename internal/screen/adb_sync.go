package screen

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"time"

	"github.com/loaful/device-slot/internal/adbbridge"
	"github.com/loaful/device-slot/internal/envelope"
)

const (
	syncChunkSize = 64 * 1024 // AOSP ADB sync DATA packet maximum
)

// pushAndVerifyJar uploads the verified embedded scrcpy-server v5.0.1 jar via
// ADB `sync:` SEND, then reads it back via ADB `sync:` RECV and verifies its
// exact byte size and SHA-256 against PinnedJarSHA256 before returning
// (v0.5.0 spec §3.2 step 3). Zero subprocesses are executed.
func pushAndVerifyJar(ctx context.Context, bridge *adbbridge.HostBridge, jarPath string, jarBytes []byte) error {
	if err := VerifyJarBytes(jarBytes); err != nil {
		return err
	}
	if err := syncSendFile(ctx, bridge, jarPath, 0o644, jarBytes); err != nil {
		return envelope.New(envelope.CodeInternal, "push scrcpy-server jar to %s: %v", jarPath, err)
	}
	readBack, err := syncRecvFile(ctx, bridge, jarPath, PinnedJarSize)
	if err != nil {
		return envelope.New(envelope.CodeInternal, "read back scrcpy-server jar from %s: %v", jarPath, err)
	}
	if err := VerifyJarBytes(readBack); err != nil {
		return envelope.New(
			envelope.CodeInternal,
			"device read-back verification failed for %s: %v",
			jarPath, err,
		)
	}
	return nil
}

func syncSendFile(ctx context.Context, bridge *adbbridge.HostBridge, remotePath string, mode uint32, data []byte) error {
	stream, err := bridge.OpenHostSync(ctx)
	if err != nil {
		return err
	}
	defer stream.Close()

	spec := fmt.Sprintf("%s,%d", remotePath, mode)
	if err := writeSyncHeader(stream, "SEND", uint32(len(spec))); err != nil {
		return err
	}
	if _, err := stream.Write([]byte(spec)); err != nil {
		return err
	}

	for off := 0; off < len(data); off += syncChunkSize {
		end := off + syncChunkSize
		if end > len(data) {
			end = len(data)
		}
		chunk := data[off:end]
		if err := writeSyncHeader(stream, "DATA", uint32(len(chunk))); err != nil {
			return err
		}
		if _, err := stream.Write(chunk); err != nil {
			return err
		}
	}

	if err := writeSyncHeader(stream, "DONE", uint32(time.Now().Unix())); err != nil {
		return err
	}

	var resp [8]byte
	if _, err := io.ReadFull(stream, resp[:]); err != nil {
		return fmt.Errorf("read sync SEND status: %w", err)
	}
	cmd := string(resp[:4])
	arg := binary.LittleEndian.Uint32(resp[4:])
	switch cmd {
	case "OKAY":
		_ = writeSyncHeader(stream, "QUIT", 0)
		return nil
	case "FAIL":
		msg := make([]byte, minUint32(arg, 4096))
		_, _ = io.ReadFull(stream, msg)
		return fmt.Errorf("adb sync SEND failed: %s", string(msg))
	default:
		return fmt.Errorf("unexpected adb sync SEND response %q", cmd)
	}
}

func syncRecvFile(ctx context.Context, bridge *adbbridge.HostBridge, remotePath string, maxBytes int) ([]byte, error) {
	stream, err := bridge.OpenHostSync(ctx)
	if err != nil {
		return nil, err
	}
	defer stream.Close()

	if err := writeSyncHeader(stream, "RECV", uint32(len(remotePath))); err != nil {
		return nil, err
	}
	if _, err := stream.Write([]byte(remotePath)); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.Grow(maxBytes)
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(stream, hdr[:]); err != nil {
			return nil, fmt.Errorf("read sync RECV packet header: %w", err)
		}
		cmd := string(hdr[:4])
		arg := binary.LittleEndian.Uint32(hdr[4:])
		switch cmd {
		case "DATA":
			if int(arg) > syncChunkSize*2 || out.Len()+int(arg) > maxBytes+4096 {
				return nil, fmt.Errorf("sync RECV size %d exceeds expected jar bound %d", out.Len()+int(arg), maxBytes)
			}
			chunk := make([]byte, arg)
			if _, err := io.ReadFull(stream, chunk); err != nil {
				return nil, fmt.Errorf("read sync RECV data: %w", err)
			}
			out.Write(chunk)
		case "DONE":
			_ = writeSyncHeader(stream, "QUIT", 0)
			return out.Bytes(), nil
		case "FAIL":
			msg := make([]byte, minUint32(arg, 4096))
			_, _ = io.ReadFull(stream, msg)
			return nil, fmt.Errorf("adb sync RECV failed: %s", string(msg))
		default:
			return nil, fmt.Errorf("unexpected adb sync RECV packet %q", cmd)
		}
	}
}

func writeSyncHeader(w io.Writer, cmd string, arg uint32) error {
	var hdr [8]byte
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
