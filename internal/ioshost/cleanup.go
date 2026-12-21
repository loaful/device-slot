package ioshost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/ios"
)

// CleanupVerifyRequest configures VerifyCleanup for a parked iOS slot.
type CleanupVerifyRequest struct {
	Client                ios.Client
	Ops                   ios.Ops
	Getenv                func(string) string
	Environ               []string
	Home                  string
	Cwd                   string
	PIDAlive              func(int) bool
	StateDir              string
	Serial                string
	Kind                  string
	DeviceSet             string
	NeedsSimShutdownCheck bool
	DryRun                bool
}

// ReadWDAJournalsForSerial returns persisted WDA runner journals targeting
// serial without mutating disk.
func ReadWDAJournalsForSerial(stateDir, serial string) ([]ios.WDARunnerJournal, error) {
	if stateDir == "" {
		return nil, nil
	}
	dir := ios.WDARunnerJournalDir(stateDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read WDA runner journal dir %s: %v", dir, err)
	}
	var out []ios.WDARunnerJournal
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
			continue
		}
		p := filepath.Join(dir, ent.Name())
		fi, serr := os.Lstat(p)
		if serr != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || fi.Size() > 16*1024 {
			continue
		}
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		var rec ios.WDARunnerJournal
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if rec.UDID == serial {
			out = append(out, rec)
		}
	}
	return out, nil
}

// VerifyCleanup checks (and when !DryRun, reconciles) WDA runner journals and,
// when simulator shutdown was pending, verifies or performs simulator shutdown.
// Under DryRun it performs strictly read-only inspection (zero process kills,
// zero simctl terminate, zero simctl shutdown).
func VerifyCleanup(ctx context.Context, req CleanupVerifyRequest) error {
	runner := ios.Runner{Environ: req.Environ}
	client := req.Client
	if client == nil {
		client = runner
	}
	ops := req.Ops
	if ops == nil {
		ops = runner
	}
	pidAlive := req.PIDAlive
	if pidAlive == nil {
		pidAlive = defaultPIDAlive
	}

	journals, err := ReadWDAJournalsForSerial(req.StateDir, req.Serial)
	if err != nil {
		return err
	}

	deviceSet := req.DeviceSet
	if deviceSet == "" {
		for _, j := range journals {
			if j.DeviceSet != "" {
				deviceSet = j.DeviceSet
				break
			}
		}
	}

	xcrunPath := ""
	ensureXcrun := func() (string, error) {
		if xcrunPath != "" {
			return xcrunPath, nil
		}
		p, ferr := client.FindXcrun(req.Getenv)
		if ferr != nil {
			return "", envelope.New(
				envelope.CodeCleanupPending,
				"xcrun unavailable; cannot verify iOS cleanup for slot %s: %v",
				req.Serial, ferr,
			)
		}
		xcrunPath = p
		return xcrunPath, nil
	}

	if len(journals) > 0 {
		if req.DryRun {
			return envelope.New(
				envelope.CodeCleanupPending,
				"iOS slot %s has %d unreconciled WDA runner journal(s); run unpark without --dry-run to clean up",
				req.Serial, len(journals),
			)
		}
		xp, xerr := ensureXcrun()
		if xerr != nil {
			return xerr
		}
		_, failures, _ := runner.ReapOrphanWDARunnersDetailed(ctx, req.StateDir, xp, pidAlive)
		for _, f := range failures {
			if f.UDID == req.Serial {
				return envelope.New(
					envelope.CodeCleanupPending,
					"iOS slot %s orphan WDA runner cleanup unconfirmed: %v",
					req.Serial, f.Err,
				)
			}
		}
		remaining, rerr := ReadWDAJournalsForSerial(req.StateDir, req.Serial)
		if rerr != nil {
			return rerr
		}
		if len(remaining) > 0 {
			return envelope.New(
				envelope.CodeCleanupPending,
				"iOS slot %s still has %d active WDA runner journal(s) (host pid %d)",
				req.Serial, len(remaining), remaining[0].HostPID,
			)
		}
	}

	if !req.NeedsSimShutdownCheck {
		return nil
	}

	xp, xerr := ensureXcrun()
	if xerr != nil {
		return xerr
	}
	if deviceSet == "" {
		var derr error
		deviceSet, derr = ios.ResolveDeviceSet("", req.Getenv, req.Home, req.Cwd)
		if derr != nil || deviceSet == "" {
			return envelope.New(
				envelope.CodeCleanupPending,
				"cannot determine CoreSimulator device set for parked iOS simulator %s; pass --device-set",
				req.Serial,
			)
		}
	}

	sims, serr := client.ListSimulators(ctx, xp, deviceSet)
	if serr != nil {
		return envelope.New(
			envelope.CodeCleanupPending,
			"cannot inspect iOS simulator %s state: %v",
			req.Serial, serr,
		).WithRetryable(true)
	}
	sim, exists := sims[req.Serial]
	if !exists {
		return nil
	}
	state := strings.ToLower(strings.TrimSpace(sim.State))
	if state == "shutdown" {
		return nil
	}
	if req.DryRun {
		return envelope.New(
			envelope.CodeCleanupPending,
			"iOS simulator %s is still %s; run unpark without --dry-run to shut it down",
			req.Serial, state,
		)
	}

	if err := ops.ShutdownSimulator(ctx, xp, deviceSet, req.Serial); err != nil {
		return envelope.New(
			envelope.CodeCleanupPending,
			"failed to shut down iOS simulator %s: %v",
			req.Serial, err,
		).WithRetryable(true)
	}

	simsAfter, serr := client.ListSimulators(ctx, xp, deviceSet)
	if serr != nil {
		return envelope.New(
			envelope.CodeCleanupPending,
			"cannot confirm iOS simulator %s shutdown: %v",
			req.Serial, serr,
		).WithRetryable(true)
	}
	if simAfter, ok := simsAfter[req.Serial]; ok {
		afterState := strings.ToLower(strings.TrimSpace(simAfter.State))
		if afterState != "shutdown" {
			return envelope.New(
				envelope.CodeCleanupPending,
				"iOS simulator %s is still %s after shutdown",
				req.Serial, afterState,
			).WithRetryable(true)
		}
	}
	return nil
}
