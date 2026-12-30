package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/execrun"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// BorrowExecPreview is returned by `device-slot borrow exec --dry-run ... -- <cmd...>`.
type BorrowExecPreview struct {
	DryRun     bool              `json:"dry_run"`
	RequestID  string            `json:"request_id,omitempty"`
	LeaseID    string            `json:"lease_id"`
	Platform   string            `json:"platform,omitempty"`
	DeviceKind string            `json:"device_kind,omitempty"`
	Serial     string            `json:"serial,omitempty"`
	Rights     lend.Rights       `json:"rights,omitempty"`
	Command    []string          `json:"command"`
	Env        map[string]string `json:"env"`
}

type borrowExecTarget struct {
	RequestID  string
	LeaseID    string
	Platform   string
	DeviceKind string
	Serial     string
	Rights     lend.Rights
	ADBServer  string
	AndroidSer string
	IOSSocket  string
	ScreenSock string
	ExpiresAt  time.Time
}

// validate enforces that a borrow exec target carries an explicit platform,
// unexpired deadline, and at least one real scoped endpoint before dry-run
// preview or child launch (never fabricating Android env from incomplete or
// legacy control replies).
func (t borrowExecTarget) validate(now time.Time) error {
	if t.LeaseID == "" {
		return envelope.New(envelope.CodeCapabilityUnsupported, "borrow session returned incomplete exec endpoints (missing lease_id)")
	}
	if !t.ExpiresAt.IsZero() && !t.ExpiresAt.After(now) {
		return envelope.New(envelope.CodeLeaseExpired, "borrow lease %s has expired", t.LeaseID)
	}
	switch t.Platform {
	case tunnel.PlatformIOS:
		if t.IOSSocket == "" && t.ScreenSock == "" {
			return envelope.New(envelope.CodeCapabilityUnsupported, "iOS borrow %s exposes no iOS or screen endpoint", t.LeaseID)
		}
		return nil
	case tunnel.PlatformAndroid:
		if t.AndroidSer == "" {
			return envelope.New(envelope.CodeCapabilityUnsupported, "Android borrow %s returned incomplete exec endpoints (missing android_serial)", t.LeaseID)
		}
		if t.ADBServer == "" && t.ScreenSock == "" {
			return envelope.New(envelope.CodeCapabilityUnsupported, "Android borrow %s exposes no scoped ADB or screen endpoint", t.LeaseID)
		}
		return nil
	default:
		return legacyBorrowExecError(t.LeaseID)
	}
}

func (t borrowExecTarget) injectEnv() map[string]string {
	if t.Platform == tunnel.PlatformIOS {
		inject := map[string]string{
			"DEVICE_SLOT_LEASE":    t.LeaseID,
			"DEVICE_SLOT_PLATFORM": t.Platform,
		}
		if t.DeviceKind != "" {
			inject["DEVICE_SLOT_DEVICE_KIND"] = t.DeviceKind
		}
		if t.IOSSocket != "" {
			inject["DEVICE_SLOT_IOS_SOCKET"] = t.IOSSocket
		}
		if t.ScreenSock != "" {
			inject["DEVICE_SLOT_SCREEN_SOCKET"] = t.ScreenSock
		}
		return inject
	}
	inject := map[string]string{
		"DEVICE_SLOT_LEASE": t.LeaseID,
		"ANDROID_SERIAL":    t.AndroidSer,
	}
	if t.ADBServer != "" {
		inject["ADB_SERVER_SOCKET"] = t.ADBServer
	}
	if t.ScreenSock != "" {
		inject["DEVICE_SLOT_SCREEN_SOCKET"] = t.ScreenSock
	}
	return inject
}

func borrowExecVerb(program string) *registry.Verb {
	return &registry.Verb{
		Path:            []string{"borrow", "exec"},
		Summary:         "run one command with an active remote borrow's env injected without releasing the borrow",
		Mutating:        true,
		Idempotent:      false,
		PassThroughArgs: true,
		Output:          registry.OutputPassthrough,
		Flags: []registry.Flag{
			{Name: "request", Kind: registry.FlagString, Input: sanitize.ID, Help: "request id printed by borrow --detach or borrow claim --detach (br-...)"},
			{Name: "lease", Kind: registry.FlagString, Input: sanitize.ID, Help: "exact lease id of an active borrow --hold or borrow --ui session (or DEVICE_SLOT_LEASE)"},
			{Name: "dry-run", Kind: registry.FlagBool, Help: "resolve live borrow endpoints and command without running the command"},
		},
		Guardrails: []string{
			"injects the active remote borrow's exact lease env (ADB_SERVER_SOCKET, ANDROID_SERIAL, DEVICE_SLOT_SCREEN_SOCKET, DEVICE_SLOT_IOS_SOCKET, DEVICE_SLOT_LEASE) into the child only and strips stale lease env keys",
			"keeps the remote borrow alive after the child exits so repeated commands share one borrowed session until `borrow release`",
			"requires explicit --request <id> or --lease <id> (or DEVICE_SLOT_LEASE); never attaches to a latest session",
			"refuses expired, closing, or incomplete endpoint replies before dry-run preview or child launch",
			"returns the child's exact exit status; pre-launch errors (pending, ended, missing command, missing borrow) use the standard envelope/text format",
		},
		Examples: []string{
			program + " borrow exec --request br-0123456789abcdef -- adb devices",
			program + " borrow exec --lease sl-1234567890ab -- adb shell getprop ro.product.model",
			program + " borrow exec --request br-0123456789abcdef -- " + program + " screen shot -o /tmp/frame.png",
		},
		Run:  runBorrowExec,
		Text: textBorrowExecPreview,
	}
}

func runBorrowExec(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"borrow", "exec"}
	tail := in.Tail()
	if len(tail) == 0 {
		return registry.Result{}, registry.UsageFor(
			env.Program, path,
			"missing command after '--'; usage: %s borrow exec (--request <id> | --lease <id>) -- <cmd...>",
			env.Program,
		)
	}
	if in.Given("request") && in.Given("lease") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "choose one of --request and --lease")
	}

	resolvedPath, err := execrun.ResolveExecutable(tail[0], env.Cwd, env.Getenv("PATH"))
	if err != nil {
		return registry.Result{}, err
	}

	stateDir, err := StateDir(env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}

	var target borrowExecTarget
	if in.Given("request") {
		reqID, rerr := borrowRequestArg(env, in, path)
		if rerr != nil {
			return registry.Result{}, rerr
		}
		st, qerr := queryBorrowRequestExec(context.Background(), stateDir, reqID)
		if qerr != nil {
			return registry.Result{}, qerr
		}
		switch st.Phase {
		case borrowPhaseLive:
			if st.Hold == nil {
				return registry.Result{}, envelope.New(envelope.CodeInternal, "borrow request %s is live without endpoints", reqID)
			}
			h := st.Hold
			var exp time.Time
			if h.ExpiresAt != "" {
				if parsed, perr := time.Parse(time.RFC3339, h.ExpiresAt); perr == nil {
					exp = parsed
				}
			}
			target = borrowExecTarget{
				RequestID:  reqID,
				LeaseID:    h.LeaseID,
				Platform:   h.Platform,
				DeviceKind: h.DeviceKind,
				Serial:     h.Serial,
				Rights:     h.Rights,
				ADBServer:  h.ADBServerSocket,
				AndroidSer: h.AndroidSerial,
				IOSSocket:  h.DeviceSlotIOSSocket,
				ScreenSock: h.DeviceSlotScreenSocket,
				ExpiresAt:  exp,
			}
		case borrowPhaseEnded:
			return registry.Result{}, borrowRequestTerminalError(st)
		default:
			return registry.Result{}, envelope.New(envelope.CodeLeasePending, "borrow request %s is %s; wait for it to go live first", reqID, st.Phase).
				WithNextAction(env.Program + " borrow wait --request " + reqID).
				WithDetails(map[string]any{"request_id": reqID, "phase": st.Phase})
		}
	} else {
		leaseID := strings.TrimSpace(in.Str("lease"))
		if leaseID == "" {
			leaseID = strings.TrimSpace(env.Getenv("DEVICE_SLOT_LEASE"))
		}
		if leaseID == "" {
			return registry.Result{}, registry.UsageFor(
				env.Program, path,
				"--request <request-id> or --lease <lease-id> (or DEVICE_SLOT_LEASE) is required; borrow exec never attaches to latest",
			)
		}
		if why := sanitize.Check(sanitize.ID, leaseID); why != "" {
			return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "lease %q %s", leaseID, why)
		}
		ev, serr := requestBorrowControlExecEnv(context.Background(), stateDir, leaseID)
		if serr != nil {
			return registry.Result{}, serr
		}
		var exp time.Time
		if ev.ExpiresUnix > 0 {
			exp = time.Unix(ev.ExpiresUnix, 0).UTC()
		}
		target = borrowExecTarget{
			LeaseID:    ev.LeaseID,
			Platform:   ev.Platform,
			DeviceKind: ev.DeviceKind,
			Serial:     ev.Serial,
			Rights:     ev.Rights,
			ADBServer:  ev.ADBServerSocket,
			AndroidSer: ev.AndroidSerial,
			IOSSocket:  ev.IOSSocket,
			ScreenSock: ev.ScreenSocket,
			ExpiresAt:  exp,
		}
	}

	if err := target.validate(env.Now()); err != nil {
		return registry.Result{}, err
	}

	inject := target.injectEnv()
	if in.Bool("dry-run") {
		return ok(BorrowExecPreview{
			DryRun:     true,
			RequestID:  target.RequestID,
			LeaseID:    target.LeaseID,
			Platform:   target.Platform,
			DeviceKind: target.DeviceKind,
			Serial:     target.Serial,
			Rights:     target.Rights,
			Command:    tail,
			Env:        inject,
		})
	}

	strip := make([]string, 0, len(allLeaseEnvKeys))
	for _, k := range allLeaseEnvKeys {
		if _, keep := inject[k]; !keep {
			strip = append(strip, k)
		}
	}

	childExit, runErr := execrun.Run(resolvedPath, execrun.Request{
		Command:   tail,
		BaseEnv:   env.Environ(),
		PathEnv:   env.Getenv("PATH"),
		Cwd:       env.Cwd,
		InjectEnv: inject,
		StripEnv:  strip,
		Streams:   env.Streams,
	}, nil)
	if runErr != nil {
		return registry.Result{}, runErr
	}
	return registry.Result{RawExit: &childExit}, nil
}

func textBorrowExecPreview(d any) string {
	p := d.(BorrowExecPreview)
	label := p.LeaseID
	if p.RequestID != "" {
		label = p.RequestID + " (" + p.LeaseID + ")"
	}
	return fmt.Sprintf("dry-run borrow exec on %s [%s]: %s", label, p.Serial, strings.Join(p.Command, " "))
}
