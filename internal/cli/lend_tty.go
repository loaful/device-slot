package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/sanitize"
)

// lineReader hands out stdin lines one at a time. Only a line the owner
// finished with Enter counts: bytes left unterminated at EOF are dropped and
// read as EOF.
type lineReader struct {
	lines chan string
}

const maxAnswerBytes = 4096

func newLineReader(r io.Reader) *lineReader {
	lr := &lineReader{lines: make(chan string)}
	go func() {
		defer close(lr.lines)
		if r == nil {
			return
		}
		br := bufio.NewReaderSize(r, maxAnswerBytes)
		for {
			line, err := br.ReadSlice('\n')
			if err != nil {
				// EOF before a newline, a read error, or an over-long line:
				// nothing more counts as an answer.
				return
			}
			lr.lines <- string(line[:len(line)-1])
		}
	}()
	return lr
}

// ttyLendPresenter implements interactive terminal consent for `lend accept`
// (spec §§6, 7, 8). Enter, Escape, EOF, timeout, and SIGINT all cancel without
// consuming rid; only explicit typed "grant" consents and only "deny" refuses.
type ttyLendPresenter struct {
	lr     *lineReader
	errOut io.Writer
	now    func() time.Time
}

func newTTYLendPresenter(lr *lineReader, errOut io.Writer, now func() time.Time) *ttyLendPresenter {
	if now == nil {
		now = time.Now
	}
	return &ttyLendPresenter{lr: lr, errOut: errOut, now: now}
}

func (lr *lineReader) nextCtx(ctx context.Context) (string, bool) {
	select {
	case <-ctx.Done():
		return "", false
	case line, ok := <-lr.lines:
		if !ok {
			return "", false
		}
		if strings.ContainsRune(line, 0x1b) {
			return "", false
		}
		return strings.TrimSpace(line), true
	}
}

func (p *ttyLendPresenter) Present(ctx context.Context, prompt lend.ConsentPrompt) (lend.ConsentSelection, error) {
	effectiveTTL := min(prompt.RequestedTTL, prompt.MaxGrantTTL)
	if effectiveTTL <= 0 {
		effectiveTTL = prompt.MaxGrantTTL
	}
	untilLocal := p.now().Add(effectiveTTL).Local().Format("15:04")

	fmt.Fprintf(p.errOut, "\nClick-to-lend request\n")
	fmt.Fprintf(p.errOut, "  Caller:      %s\n", prompt.CallerLabel)
	fmt.Fprintf(p.errOut, "  Fingerprint: %s\n", prompt.CallerFingerprint)
	fmt.Fprintf(p.errOut, "  Broker:      %s\n", prompt.Broker)
	fmt.Fprintf(p.errOut, "  Rights:      %s\n", prompt.RequestedRights)
	if prompt.PlatformFilter != "" || prompt.KindFilter != "" {
		fmt.Fprintf(p.errOut, "  Filter:      platform=%s kind=%s\n", prompt.PlatformFilter, prompt.KindFilter)
	}
	if effectiveTTL < prompt.RequestedTTL {
		fmt.Fprintf(p.errOut, "  Duration:    %s (until %s local; clamped from requested %s)\n",
			effectiveTTL.Round(time.Second), untilLocal, prompt.RequestedTTL.Round(time.Second))
	} else {
		fmt.Fprintf(p.errOut, "  Duration:    %s (until %s local)\n",
			effectiveTTL.Round(time.Second), untilLocal)
	}
	if prompt.AdvisoryCommand != "" {
		fmt.Fprintf(p.errOut, "  Advisory:    %s (advisory and unverified — caller may run anything allowed by granted rights)\n",
			sanitize.Strip(prompt.AdvisoryCommand))
	}
	if prompt.DiscoveryErr != "" {
		fmt.Fprintf(p.errOut, "  ADB error:   %s\n", sanitize.Strip(prompt.DiscoveryErr))
	}

	fmt.Fprintf(p.errOut, "\nAvailable devices:\n")
	var readyIndices []int
	if len(prompt.Devices) == 0 {
		fmt.Fprintf(p.errOut, "  (none detected)\n")
	}
	for i, d := range prompt.Devices {
		idx := i + 1
		status := d.State
		switch {
		case d.Busy:
			status = "busy (" + sanitize.Strip(d.BusyReason) + ")"
		case d.Ready():
			if d.RequiresBoot && d.State == "shutdown" {
				status = "shutdown (boots on grant)"
			} else {
				status = "ready"
			}
			readyIndices = append(readyIndices, i)
		case d.State == "unauthorized":
			status = "unauthorized (accept the USB debugging prompt on the phone)"
		case d.State == "offline":
			status = "offline"
		}
		fmt.Fprintf(p.errOut, "  [%d] [%s/%s] %s (%s) — %s\n", idx, d.EffectivePlatform(), d.EffectiveDeviceKind(), sanitize.Strip(d.DisplayName()), d.Serial, status)
	}

	if len(readyIndices) == 0 {
		fmt.Fprintf(p.errOut, "\nNo ready matching device available.\n")
		fmt.Fprintf(p.errOut, "Type \"deny\" to refuse, or press Enter to Cancel [Cancel]: ")
		ans, ok := p.lr.nextCtx(ctx)
		if !ok {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}
		if strings.EqualFold(ans, "deny") {
			if len(prompt.Devices) == 0 && prompt.DiscoveryErr == "" {
				return lend.ConsentSelection{Action: lend.ActionDeny, DenyCode: envelope.CodeNotFound, Reason: lend.DenyReasonNoMatchingDevice}, nil
			}
			return lend.ConsentSelection{Action: lend.ActionDeny}, nil
		}
		return lend.ConsentSelection{Action: lend.ActionCancel}, nil
	}

	chosen := prompt.Devices[readyIndices[0]]
	if len(readyIndices) > 1 {
		fmt.Fprintf(p.errOut, "\nChoose phone number (1-%d), \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", len(prompt.Devices))
		ans, ok := p.lr.nextCtx(ctx)
		if !ok || ans == "" {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}
		if strings.EqualFold(ans, "deny") {
			return lend.ConsentSelection{Action: lend.ActionDeny}, nil
		}
		num, err := strconv.Atoi(ans)
		if err != nil || num < 1 || num > len(prompt.Devices) {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}
		cand := prompt.Devices[num-1]
		if !cand.Ready() {
			return lend.ConsentSelection{Action: lend.ActionCancel}, nil
		}
		chosen = cand
	}

	model := sanitize.Strip(chosen.DisplayName())
	untilLocal = p.now().Add(effectiveTTL).Local().Format("15:04")
	fmt.Fprintf(p.errOut, "\n")
	switch prompt.RequestedRights {
	case lend.RightsDebug:
		if chosen.EffectivePlatform() == "ios" {
			if chosen.ScreenEligible() {
				fmt.Fprintf(p.errOut, "Grant remote iOS debugging on %s\n", model)
				fmt.Fprintf(p.errOut, "Anyone using the caller's computer account can install, launch, inspect apps/logs, read/write app data, and view/control the screen on this iOS device until %s. Apps installed or changes made remain after the lend ends.\n", untilLocal)
				if chosen.IsVirtual() {
					fmt.Fprintf(p.errOut, "Notice: Debug rights let the borrower run programs on this Mac as you.\n")
				}
				fmt.Fprintf(p.errOut, "Type \"grant\" to Grant remote iOS debugging on %s, \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", model)
			} else {
				fmt.Fprintf(p.errOut, "Grant remote iOS CLI debugging on %s\n", model)
				fmt.Fprintf(p.errOut, "Anyone using the caller's computer account can install, launch, inspect apps/logs, capture screenshots, and read/write app data on this iOS device until %s (CLI-only; no live screen stream). Apps installed or changes made remain after the lend ends.\n", untilLocal)
				if chosen.IsVirtual() {
					fmt.Fprintf(p.errOut, "Notice: Debug rights let the borrower run programs on this Mac as you.\n")
				}
				fmt.Fprintf(p.errOut, "Type \"grant\" to Grant remote iOS CLI debugging on %s, \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", model)
			}
		} else {
			fmt.Fprintf(p.errOut, "Grant full ADB debugging on %s\n", model)
			fmt.Fprintf(p.errOut, "Anyone using the caller's computer account can install, run, and read app data on this phone until %s (includes ADB shell, pushing/running binaries, and screen view/input). Apps installed or changes made remain after the lend ends.\n", untilLocal)
			if chosen.IsVirtual() {
				fmt.Fprintf(p.errOut, "Notice: Virtual device can reach this Mac's loopback services under Debug rights.\n")
			}
			fmt.Fprintf(p.errOut, "Type \"grant\" to Grant full ADB debugging on %s, \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", model)
		}
	case lend.RightsInteract:
		fmt.Fprintf(p.errOut, "Grant screen view and input on %s until %s (touch/key/text/scroll; no clipboard or ADB shell).\n", model, untilLocal)
		fmt.Fprintf(p.errOut, "Type \"grant\" to Grant screen view and input on %s, \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", model)
	case lend.RightsView:
		fmt.Fprintf(p.errOut, "Grant view-only screen access on %s until %s (no input, no clipboard, no ADB shell).\n", model, untilLocal)
		fmt.Fprintf(p.errOut, "Type \"grant\" to Grant view-only screen on %s, \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", model)
	default:
		fmt.Fprintf(p.errOut, "Grant read-only device info on %s until %s (no screen or ADB shell).\n", model, untilLocal)
		fmt.Fprintf(p.errOut, "Type \"grant\" to Grant read-only device info on %s, \"deny\" to refuse, or press Enter to Cancel [Cancel]: ", model)
	}

	ans, ok := p.lr.nextCtx(ctx)
	if !ok || ans == "" {
		return lend.ConsentSelection{Action: lend.ActionCancel}, nil
	}
	switch strings.ToLower(ans) {
	case "grant":
		return lend.ConsentSelection{
			Action:         lend.ActionGrant,
			Serial:         chosen.Serial,
			Platform:       chosen.EffectivePlatform(),
			DeviceKind:     chosen.EffectiveDeviceKind(),
			TransportID:    chosen.EffectiveTransportID(),
			DeviceSet:      chosen.DeviceSet,
			CoreDeviceID:   chosen.CoreDeviceID,
			WDAEligibility: chosen.WDAEligibility,
			Rights:         prompt.RequestedRights,
			TTL:            effectiveTTL,
		}, nil
	case "deny":
		return lend.ConsentSelection{
			Action: lend.ActionDeny,
		}, nil
	default:
		return lend.ConsentSelection{Action: lend.ActionCancel}, nil
	}
}
