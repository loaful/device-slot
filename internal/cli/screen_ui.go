package cli

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/screenui"
)

// screenUISocketPoll is how often `screen ui` checks that its screen.sock
// still exists; the screen session removes the socket when it ends.
const screenUISocketPoll = 500 * time.Millisecond

func screenUIVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:     []string{"screen", "ui"},
		Summary:  "open an embedded loopback WebUI to watch and control a screen.sock in the browser",
		Mutating: true,
		Flags: screenClientFlags(
			registry.Flag{Name: "no-open", Kind: registry.FlagBool, Help: "print the single-use launch URL instead of opening the default browser"},
			registry.Flag{Name: "owner", Kind: registry.FlagString, Input: sanitize.ID, Help: "lease owner identifier for the page's release button (default: the same owner resolution as release)"},
		),
		Guardrails: []string{
			"binds only tcp4 127.0.0.1:0 for this process; a single-use #boot= fragment (never in argv) becomes an in-memory session token",
			"exact Host/Origin on every request and WebSocket upgrade; no cookies or CORS; CSP frame-ancestors 'none'",
			"view-rights sessions are read-only: the bridge refuses every input record and the page shows no controls",
			"the page shows a lease countdown and a release button only for a lease proven to serve this socket (local lease of the same owner, or this caller's borrow --hold)",
			"runs until Ctrl-C or the screen session ends (its screen.sock disappears)",
		},
		Examples: []string{
			program + " screen ui --serial emulator-5554",
			program + " screen ui --socket \"$DEVICE_SLOT_SCREEN_SOCKET\" --no-open",
		},
		Run:  runScreenUI,
		Text: textScreenUI,
	}
}

type screenUIInfo struct {
	Socket     string         `json:"socket"`
	Origin     string         `json:"origin,omitempty"`
	URL        string         `json:"url,omitempty"`
	Opened     bool           `json:"opened"`
	Rights     screen.Rights  `json:"rights,omitempty"`
	BootPhase  string         `json:"boot_phase,omitempty"`
	Width      uint32         `json:"width,omitempty"`
	Height     uint32         `json:"height,omitempty"`
	DeviceName string         `json:"device_name,omitempty"`
	Lease      *screenUILease `json:"lease,omitempty"`
	DryRun     bool           `json:"dry_run,omitempty"`
}

func textScreenUI(d any) string {
	info := d.(screenUIInfo)
	if info.DryRun {
		return fmt.Sprintf("dry-run screen ui socket=%s open=%v", info.Socket, info.Opened)
	}
	if info.BootPhase != "" && info.Width == 0 {
		if info.URL != "" {
			return fmt.Sprintf("screen ui ready (booting: %s): open %s", info.BootPhase, info.URL)
		}
		return fmt.Sprintf("screen ui opened in the default browser (booting: %s) at %s; press Ctrl-C to stop", info.BootPhase, info.Origin)
	}
	if info.URL != "" {
		return fmt.Sprintf("screen ui ready (%s, %dx%d): open %s", info.Rights, info.Width, info.Height, info.URL)
	}
	return fmt.Sprintf("screen ui opened in the default browser (%s, %dx%d) at %s; press Ctrl-C to stop", info.Rights, info.Width, info.Height, info.Origin)
}

func runScreenUI(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"screen", "ui"}
	sockPath, err := resolveScreenUISocket(env, in, path)
	if err != nil {
		return registry.Result{}, err
	}
	noOpen := in.Bool("no-open")
	if in.Bool("dry-run") {
		return ok(screenUIInfo{Socket: sockPath, Opened: !noOpen, DryRun: true})
	}

	// Fail fast, before binding any listener, when no screen session serves
	// the socket. Probe returns immediately on either RecordHello or a
	// pre-Hello RecordStatus(booting) so standalone `screen ui` opens during
	// cold simulator boot instead of timing out before Hello arrives (S2-7).
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 10*time.Second)
	probeRes, err := screen.Probe(probeCtx, sockPath)
	probeCancel()
	if err != nil {
		return registry.Result{}, err
	}
	var probedRights screen.Rights
	if probeRes.HasHello {
		probedRights = probeRes.Hello.Rights
	}

	lease := resolveScreenUILease(env, in, sockPath, probedRights)
	cfg := screenui.Config{SocketPath: sockPath, Now: env.Now}
	if lease != nil {
		cfg.Lease = lease.read
		cfg.Release = lease.release
	}
	srv, err := screenui.Start(cfg)
	if err != nil {
		return registry.Result{}, err
	}
	defer srv.Close()

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		return registry.Result{}, err
	}
	info := screenUIInfo{
		Socket: sockPath,
		Origin: srv.Origin(),
		Lease:  lease,
	}
	if probeRes.HasHello {
		info.Rights = probeRes.Hello.Rights
		info.Width = probeRes.Hello.Width
		info.Height = probeRes.Hello.Height
		info.DeviceName = probeRes.Hello.DeviceName
	} else if probeRes.Booting {
		info.BootPhase = probeRes.BootPhase
	}
	var warnings []string
	if noOpen {
		info.URL = launchURL
	} else {
		svc := servicesOf(env)
		openCtx, openCancel := context.WithTimeout(context.Background(), 15*time.Second)
		var oerr error
		if svc.mac == nil {
			oerr = envelope.New(envelope.CodeCapabilityUnsupported, "opening a browser is supported only on macOS")
		} else {
			oerr = openLendPageURL(openCtx, svc.mac, launchURL)
		}
		openCancel()
		if oerr != nil {
			// The URL is single-use and only reaches this process's own
			// stdout, so hand it to the user rather than failing.
			info.URL = launchURL
			warnings = append(warnings, "could not open the default browser ("+envelope.As(oerr).Message+"); open the url yourself")
		} else {
			info.Opened = true
		}
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)

	meta := envelope.MetaFor("screen.ui", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta, Warnings: warnings}, textScreenUI)

	ticker := time.NewTicker(screenUISocketPoll)
	defer ticker.Stop()
	exitCode := 0
	for {
		select {
		case sig := <-sigCh:
			if sig == unix.SIGINT {
				exitCode = 130
			} else {
				exitCode = 143
			}
		case <-ticker.C:
			if _, serr := os.Stat(sockPath); serr == nil {
				continue
			}
		}
		break
	}
	_ = srv.Close()
	return registry.Result{RawExit: &exitCode}, nil
}
