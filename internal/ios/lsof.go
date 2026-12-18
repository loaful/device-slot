package ios

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// DefaultLsofPath is macOS's absolute lsof binary path (spec §5, §10 item 14).
const DefaultLsofPath = "/usr/sbin/lsof"

const lsofCheckTimeout = 5 * time.Second

// TCPListener describes one listening TCP socket reported by lsof.
type TCPListener struct {
	PID        int
	Host       string
	Port       int
	IsLoopback bool
	RawName    string
}

// LoopbackGateResult summarizes the positive loopback verification for one PID.
type LoopbackGateResult struct {
	Listeners   []TCPListener
	HasWDAPort  bool
	HasMJPEG    bool
	NonLoopback []TCPListener
}

// CheckLoopbackListeners runs `/usr/sbin/lsof -nP -a -p <pid> -iTCP -sTCP:LISTEN`
// and enforces the hard loopback-only gate (v1.0.0 spec §5, Goal 02 BOUNDARIES):
//   - ANY non-loopback bind (`*`, `0.0.0.0`, `::`, LAN IP, or unparseable host)
//     fails closed with NotLoopback=true.
//   - Must POSITIVELY observe loopback listeners on BOTH configured ports
//     (wdaPort and mjpegPort); an empty result or missing port fails closed.
func (r Runner) CheckLoopbackListeners(
	ctx context.Context,
	tracker *ProcessTracker,
	lsofPath string,
	pid int,
	wdaPort int,
	mjpegPort int,
) (LoopbackGateResult, error) {
	if pid <= 1 {
		return LoopbackGateResult{}, envelope.New(envelope.CodeInvalidInput, "lsof loopback gate requires valid runner pid")
	}
	if wdaPort < 1 || wdaPort > 65535 || mjpegPort < 1 || mjpegPort > 65535 || wdaPort == mjpegPort {
		return LoopbackGateResult{}, envelope.New(envelope.CodeInvalidInput, "lsof loopback gate requires two distinct valid ports")
	}
	if lsofPath == "" {
		lsofPath = DefaultLsofPath
	}
	cmdCtx, cancel := context.WithTimeout(ctx, lsofCheckTimeout)
	defer cancel()

	var stdout, stderr bytes.Buffer
	err := runTracked(cmdCtx, tracker, lsofPath, []string{
		"-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN",
	}, r.baseEnv(), nil, &stdout, &stderr)
	if tracker != nil && tracker.Stopped() {
		return LoopbackGateResult{}, err
	}
	// Always parse stdout first so any non-loopback bind is immediately
	// classified and rejected even if lsof also exited non-zero.
	listeners, perr := ParseLsofTCPListeners(pid, stdout.Bytes())
	if perr != nil {
		return LoopbackGateResult{}, perr
	}
	res := EvaluateLoopbackListeners(listeners, wdaPort, mjpegPort)
	if len(res.NonLoopback) > 0 {
		return res, envelope.New(envelope.CodeGuardRefused, "WDA runner bound non-loopback TCP listener")
	}
	// Fail closed on any incomplete/non-zero lsof scan: never trust partial output (S1-4).
	if err != nil {
		return res, envelope.New(envelope.CodeCapabilityUnsupported, "lsof loopback scan did not complete cleanly")
	}
	if !res.HasWDAPort || !res.HasMJPEG {
		return res, envelope.New(envelope.CodeCapabilityUnsupported, "lsof did not positively observe loopback listeners on both WDA ports")
	}
	return res, nil
}

// ParseLsofTCPListeners parses `lsof -nP -a -p <pid> -iTCP -sTCP:LISTEN`
// stdout lines. Fails closed if any listener line for pid has an unparseable
// address.
func ParseLsofTCPListeners(wantPID int, raw []byte) ([]TCPListener, error) {
	var out []TCPListener
	lines := strings.Split(string(raw), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "COMMAND") {
			continue
		}
		fields := strings.Fields(trimmed)
		// Expected columns: COMMAND PID USER FD TYPE DEVICE SIZE/OFF NODE NAME [(LISTEN)]
		// Example: WebDriver 30056 est9 3u IPv4 0x... 0t0 TCP 127.0.0.1:18100 (LISTEN)
		if len(fields) < 9 {
			continue
		}
		pid, err := strconv.Atoi(fields[1])
		if err != nil || (wantPID > 0 && pid != wantPID) {
			continue
		}
		// Locate TCP token and listener endpoint immediately after it.
		tcpIdx := -1
		for i := 4; i < len(fields)-1; i++ {
			if fields[i] == "TCP" {
				tcpIdx = i
				break
			}
		}
		if tcpIdx < 0 || tcpIdx+1 >= len(fields) {
			continue
		}
		// Must be a LISTEN socket.
		tail := strings.Join(fields[tcpIdx+1:], " ")
		if !strings.Contains(tail, "(LISTEN)") {
			continue
		}
		addrToken := fields[tcpIdx+1]
		host, port, loopback, err := parseLsofEndpoint(addrToken)
		if err != nil {
			// Unparseable address fails closed as non-loopback!
			out = append(out, TCPListener{
				PID:        pid,
				Host:       addrToken,
				Port:       0,
				IsLoopback: false,
				RawName:    addrToken,
			})
			continue
		}
		out = append(out, TCPListener{
			PID:        pid,
			Host:       host,
			Port:       port,
			IsLoopback: loopback,
			RawName:    addrToken,
		})
	}
	return out, nil
}

// EvaluateLoopbackListeners inspects parsed listeners against the required
// (wdaPort, mjpegPort) pair.
func EvaluateLoopbackListeners(listeners []TCPListener, wdaPort, mjpegPort int) LoopbackGateResult {
	res := LoopbackGateResult{Listeners: listeners}
	for _, ln := range listeners {
		if !ln.IsLoopback {
			res.NonLoopback = append(res.NonLoopback, ln)
			continue
		}
		if ln.Port == wdaPort {
			res.HasWDAPort = true
		}
		if ln.Port == mjpegPort {
			res.HasMJPEG = true
		}
	}
	return res
}

func parseLsofEndpoint(token string) (host string, port int, loopback bool, err error) {
	// Formats produced by `lsof -nP -iTCP -sTCP:LISTEN`:
	//   127.0.0.1:8100
	//   [::1]:8100
	//   *:8100
	//   0.0.0.0:8100
	//   [::]:8100
	//   192.168.1.5:8100
	lastColon := strings.LastIndexByte(token, ':')
	if lastColon <= 0 || lastColon == len(token)-1 {
		return "", 0, false, fmt.Errorf("malformed lsof endpoint %q", token)
	}
	hostPart := token[:lastColon]
	portPart := token[lastColon+1:]
	p, err := strconv.Atoi(portPart)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, false, fmt.Errorf("malformed lsof port %q", portPart)
	}
	if hostPart == "*" {
		return "*", p, false, nil
	}
	cleanHost := strings.TrimSuffix(strings.TrimPrefix(hostPart, "["), "]")
	addr, err := netip.ParseAddr(cleanHost)
	if err != nil {
		return cleanHost, p, false, nil
	}
	addr = addr.Unmap()
	// Wildcard/unspecified (0.0.0.0, ::) is NOT loopback.
	return addr.String(), p, addr.IsLoopback(), nil
}
