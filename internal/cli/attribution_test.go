package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/tunnel"
)

type cliFakeFallbackDirect struct {
	reason     tunnel.FallbackReason
	callerErr  error
	hostErr    error
	callerAttr *tunnel.PathAttribution
	hostAttr   *tunnel.PathAttribution
}

func (f *cliFakeFallbackDirect) EstablishCaller(_ context.Context, _ lend.DirectAttemptParams) (*lend.DirectResult, error) {
	time.Sleep(15 * time.Millisecond)
	return &lend.DirectResult{Attribution: f.callerAttr}, &lend.DirectFallbackError{
		Reason:      f.reason,
		Err:         f.callerErr,
		Attribution: f.callerAttr,
	}
}

func (f *cliFakeFallbackDirect) EstablishHost(_ context.Context, _ lend.DirectAttemptParams, _ <-chan lend.PathCandidates) (*lend.DirectResult, error) {
	time.Sleep(15 * time.Millisecond)
	return &lend.DirectResult{Attribution: f.hostAttr}, &lend.DirectFallbackError{
		Reason:      f.reason,
		Err:         f.hostErr,
		Attribution: f.hostAttr,
	}
}

func TestCLIBorrowAndLendAttributionEventsHistoryAndZeroSecretSentinels(t *testing.T) {
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-CLI-ATTR", "USB-OTHER", map[string]string{
		"ro.product.model":     "Pixel_9",
		"ro.build.version.sdk": "35",
	})
	ownerStateDir := shortCLIStateDir(t, "ds-attr-ost-")
	callerStateDir := shortCLIStateDir(t, "ds-attr-cst-")
	ownerHome := shortCLIStateDir(t, "ds-attr-ohm-")
	callerHome := shortCLIStateDir(t, "ds-attr-chm-")

	// Seed owner lend config with broker + auto transport + STUN enabled.
	stunOn := true
	if _, err := lend.SaveConfig(ownerStateDir, lend.Config{
		Version:   lend.ConfigVersion,
		Brokers:   []string{brokerURL},
		Transport: lend.TransportAuto,
		STUN:      &stunOn,
		STUNURI:   "stun:198.51.100.77:54321",
	}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	const (
		sentinelIPv4 = "198.51.100.77"
		sentinelIPv6 = "2001:db8:cafe::99"
		sentinelPort = "54321"
		sentinelUser = "sentineluser"
		sentinelURL  = "https://sentineluser:secret@secret.example.invalid:54321/path"
		sentinelSTUN = "stun:198.51.100.77:54321"
	)

	direct := &cliFakeFallbackDirect{
		reason: tunnel.FallbackLaneHandshakeFailed,
		callerErr: errors.New("lane auth failed to " + sentinelIPv4 + ":" + sentinelPort +
			" [" + sentinelIPv6 + "]:" + sentinelPort + " " + sentinelURL + " user=" + sentinelUser),
		hostErr: errors.New("host lane auth failed from " + sentinelIPv4 + ":" + sentinelPort + " " + sentinelSTUN + " user=" + sentinelUser),
		callerAttr: &tunnel.PathAttribution{
			Phases: tunnel.PhaseMilestones{
				GatherMS:          11,
				FirstRemoteWaveMS: 22,
				ICESelectedMS:     55,
				QUICMS:            35,
				LaneAuthMS:        19,
			},
			Candidates: tunnel.CandidateCounts{
				Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
				Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
				Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1}},
			},
			SelectedPair: tunnel.SelectedPairAttribution{
				LocalType:  tunnel.CandidateType(sentinelIPv4),
				RemoteType: tunnel.CandidateType(sentinelURL),
				Family:     tunnel.AddressFamily(sentinelIPv6),
			},
		},
		hostAttr: &tunnel.PathAttribution{
			Phases: tunnel.PhaseMilestones{
				GatherMS:          14,
				FirstRemoteWaveMS: 26,
				ICESelectedMS:     58,
				QUICMS:            38,
				LaneAuthMS:        21,
			},
			Candidates: tunnel.CandidateCounts{
				Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1}},
				Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1}},
				Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 2, Srflx: 1}},
			},
			SelectedPair: tunnel.SelectedPairAttribution{
				LocalType:  tunnel.CandidateTypeHost,
				RemoteType: tunnel.CandidateTypeSrflx,
				Family:     tunnel.AddrFamilyIPv4,
			},
		},
	}

	fakeADB := borrowTestADBClient{
		devices: map[string]adb.DeviceInfo{
			"USB-CLI-ATTR": {
				Serial: "USB-CLI-ATTR",
				State:  "device",
				Props:  map[string]string{"model": "Pixel_9", "transport_id": "17"},
			},
		},
	}

	callerEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR": callerStateDir,
		"HOME":                  callerHome,
	}
	ownerEnv := map[string]string{
		"DEVICE_SLOT_STATE_DIR":   ownerStateDir,
		"ANDROID_ADB_SERVER_PORT": adbPort,
		"HOME":                    ownerHome,
	}

	borrowErrR, borrowErrW := io.Pipe()
	borrowOutR, borrowOutW := io.Pipe()
	holdLineCh := make(chan string, 1)
	go func() {
		r := bufio.NewReader(borrowOutR)
		line, _ := r.ReadString('\n')
		holdLineCh <- line
		_, _ = io.Copy(io.Discard, r)
	}()
	borrowDone := make(chan int, 1)
	go func() {
		defer borrowErrW.Close()
		defer borrowOutW.Close()
		code := Execute(BuildFor("device-slot"), Process{
			Argv0: "device-slot",
			Args: []string{
				"--json", "borrow",
				"--broker", brokerURL,
				"--rights", "debug",
				"--ttl", "2m",
				"--transport", "auto",
				"--stun", sentinelSTUN,
				"--hold",
			},
			Getenv:         func(k string) string { return callerEnv[k] },
			Home:           callerHome,
			Cwd:            callerHome,
			DirectProvider: direct,
			Streams: envelope.Streams{
				In:  strings.NewReader(""),
				Out: borrowOutW,
				Err: borrowErrW,
			},
		})
		borrowDone <- code
	}()

	errReader := bufio.NewReader(borrowErrR)
	linkLine, err := errReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read lend_link event: %v (stdout=%q)", err, <-holdLineCh)
	}
	var linkEv lendLinkEvent
	if err := json.Unmarshal([]byte(linkLine), &linkEv); err != nil || linkEv.Event != "lend_link" {
		t.Fatalf("unexpected lend_link: err=%v raw=%q", err, linkLine)
	}

	var (
		lendOut bytes.Buffer
		lendErr bytes.Buffer
		lendRC  = make(chan int, 1)
	)
	go func() {
		code := Execute(BuildFor("device-slot"), Process{
			Argv0:          "device-slot",
			Args:           []string{"--json", "lend", "accept"},
			Getenv:         func(k string) string { return ownerEnv[k] },
			Home:           ownerHome,
			Cwd:            ownerHome,
			ADB:            fakeADB,
			DirectProvider: direct,
			LendPresenter: lend.PresenterFunc(func(_ context.Context, _ lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{
					Action: lend.ActionGrant,
					Serial: "USB-CLI-ATTR",
					Rights: lend.RightsDebug,
					TTL:    2 * time.Minute,
				}, nil
			}),
			Streams: envelope.Streams{
				In:  strings.NewReader(linkEv.DirectURL + "\n"),
				Out: &lendOut,
				Err: &lendErr,
			},
		})
		lendRC <- code
	}()

	connLine, err := errReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow_connected: %v", err)
	}
	var connEv borrowConnectedEvent
	if err := json.Unmarshal([]byte(connLine), &connEv); err != nil || connEv.Event != "borrow_connected" {
		t.Fatalf("unexpected borrow_connected: err=%v raw=%q", err, connLine)
	}
	if connEv.Path != string(tunnel.PathRelay) || connEv.FallbackReason != tunnel.FallbackLaneHandshakeFailed {
		t.Fatalf("borrow_connected path/fallback = (%q,%q), want (relay, lane_handshake_failed)", connEv.Path, connEv.FallbackReason)
	}
	if connEv.Attribution == nil || connEv.Attribution.NegotiateMS <= 0 || connEv.Attribution.DirectAttemptMS <= 0 || connEv.Attribution.Phases.LaneAuthMS != 19 {
		t.Fatalf("borrow_connected attribution missing expected phases: %+v", connEv.Attribution)
	}

	// Read borrow --hold stdout JSON to get lease_id, then release cleanly.
	holdLine := <-holdLineCh
	var holdResp struct {
		OK   bool           `json:"ok"`
		Data borrowHoldInfo `json:"data"`
	}
	if err := json.Unmarshal([]byte(holdLine), &holdResp); err != nil || !holdResp.OK {
		t.Fatalf("invalid borrow hold response: err=%v raw=%q", err, holdLine)
	}

	var relOut, relErr bytes.Buffer
	rcRel := Execute(BuildFor("device-slot"), Process{
		Argv0:  "device-slot",
		Args:   []string{"--json", "borrow", "release", "--lease", holdResp.Data.LeaseID},
		Getenv: func(k string) string { return callerEnv[k] },
		Home:   callerHome,
		Cwd:    callerHome,
		Streams: envelope.Streams{
			In:  strings.NewReader(""),
			Out: &relOut,
			Err: &relErr,
		},
	})
	if rcRel != 0 {
		t.Fatalf("borrow release exit=%d out=%s err=%s", rcRel, relOut.String(), relErr.String())
	}

	endedLine, err := errReader.ReadString('\n')
	if err != nil {
		t.Fatalf("read borrow_ended: %v", err)
	}
	var endedEv borrowEndedEvent
	if err := json.Unmarshal([]byte(endedLine), &endedEv); err != nil || endedEv.Event != "borrow_ended" {
		t.Fatalf("unexpected borrow_ended: err=%v raw=%q", err, endedLine)
	}
	if endedEv.CloseReport == nil || endedEv.CloseReport.FallbackReason != tunnel.FallbackLaneHandshakeFailed ||
		endedEv.CloseReport.NegotiateMS <= 0 || endedEv.CloseReport.DirectAttemptMS <= 0 || endedEv.CloseReport.SetupMS <= 0 ||
		endedEv.CloseReport.Attribution == nil {
		t.Fatalf("borrow_ended CloseReport missing attribution fields: %+v", endedEv.CloseReport)
	}

	if code := <-borrowDone; code != 0 {
		t.Fatalf("borrow --hold exit=%d", code)
	}
	if code := <-lendRC; code != 0 {
		t.Fatalf("lend accept exit=%d out=%s err=%s", code, lendOut.String(), lendErr.String())
	}

	// Verify lend_active event on owner stderr includes fallback_reason and owner_attribution.
	lendActiveLine := strings.TrimSpace(lendErr.String())
	var lendActiveEv map[string]any
	if err := json.Unmarshal([]byte(lendActiveLine), &lendActiveEv); err != nil || lendActiveEv["event"] != "lend_active" {
		t.Fatalf("unexpected lend_active event: err=%v raw=%q", err, lendActiveLine)
	}
	if lendActiveEv["fallback_reason"] != string(tunnel.FallbackLaneHandshakeFailed) {
		t.Fatalf("lend_active fallback_reason = %v, want lane_handshake_failed", lendActiveEv["fallback_reason"])
	}
	if lendActiveEv["owner_attribution"] == nil {
		t.Fatalf("lend_active missing owner_attribution: %s", lendActiveLine)
	}

	// Verify `lend status --json` and text output surface owner_attribution + caller_attribution.
	var statusJSONOut, statusJSONErr bytes.Buffer
	if rc := Execute(BuildFor("device-slot"), Process{
		Argv0:  "device-slot",
		Args:   []string{"--json", "lend", "status"},
		Getenv: func(k string) string { return ownerEnv[k] },
		Home:   ownerHome,
		Cwd:    ownerHome,
		Streams: envelope.Streams{
			In:  strings.NewReader(""),
			Out: &statusJSONOut,
			Err: &statusJSONErr,
		},
	}); rc != 0 {
		t.Fatalf("lend status --json exit=%d err=%s", rc, statusJSONErr.String())
	}
	var statusResp struct {
		OK   bool             `json:"ok"`
		Data lendStatusOutput `json:"data"`
	}
	if err := json.Unmarshal(statusJSONOut.Bytes(), &statusResp); err != nil || !statusResp.OK || len(statusResp.Data.Recent) == 0 {
		t.Fatalf("invalid lend status response: err=%v raw=%s", err, statusJSONOut.String())
	}
	rec := statusResp.Data.Recent[0]
	if rec.OwnerAttribution == nil || rec.CallerAttribution == nil {
		t.Fatalf("lend status missing separate owner/caller attribution: %+v", rec)
	}
	if rec.OwnerAttribution.Phases.LaneAuthMS != 21 || rec.CallerAttribution.Phases.LaneAuthMS != 19 {
		t.Fatalf("owner/caller lane_auth_ms mismatch: owner=%d caller=%d",
			rec.OwnerAttribution.Phases.LaneAuthMS, rec.CallerAttribution.Phases.LaneAuthMS)
	}

	var statusTextOut, statusTextErr bytes.Buffer
	if rc := Execute(BuildFor("device-slot"), Process{
		Argv0:  "device-slot",
		Args:   []string{"lend", "status"},
		Getenv: func(k string) string { return ownerEnv[k] },
		Home:   ownerHome,
		Cwd:    ownerHome,
		Streams: envelope.Streams{
			In:     strings.NewReader(""),
			Out:    &statusTextOut,
			Err:    &statusTextErr,
			OutTTY: true,
		},
	}); rc != 0 {
		t.Fatalf("lend status text exit=%d err=%s", rc, statusTextErr.String())
	}
	textOut := statusTextOut.String()
	if !strings.Contains(textOut, "path=relay") || !strings.Contains(textOut, "fallback=lane_handshake_failed") || !strings.Contains(textOut, "negotiate_ms=") {
		t.Fatalf("lend status text missing path/fallback/negotiate_ms: %s", textOut)
	}

	// Required zero-secret sentinel regex assertion across borrow_connected,
	// borrow_ended, owner CloseReport, owner_attribution, caller_attribution,
	// and history.jsonl.
	histBytes, err := os.ReadFile(lend.HistoryPath(ownerStateDir))
	if err != nil {
		t.Fatalf("read history.jsonl: %v", err)
	}
	ownerAttrJSON, _ := json.Marshal(rec.OwnerAttribution)
	callerAttrJSON, _ := json.Marshal(rec.CallerAttribution)
	ownerRepJSON, _ := json.Marshal(rec.CloseReport)

	// Full serialized HistoryEntry with only the existing v0.6.0 broker URL
	// omitted (RFC3339 timestamps stripped below) to verify zero leakage across
	// every other field of history.jsonl.
	recNoBroker := rec
	recNoBroker.Broker = ""
	fullHistJSON, _ := json.Marshal(recNoBroker)

	// Serialized lendui StateSnapshot for the ended session (broker omitted).
	uiSnap := lendui.StateSnapshot{
		Version:           2,
		Phase:             lendui.PhaseEnded,
		TerminalCause:     rec.Cause,
		TerminalDetail:    rec.Detail,
		CloseReport:       rec.CloseReport,
		OwnerAttribution:  rec.OwnerAttribution,
		CallerAttribution: rec.CallerAttribution,
		EndedAt:           rec.EndedAt,
	}
	uiSnapJSON, _ := json.Marshal(uiSnap)

	rfc3339Re := regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)
	zeroSecretRegexes := []*regexp.Regexp{
		regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`),
		regexp.MustCompile(`(?i)\b[0-9a-f]{1,4}:[0-9a-f:]*:[0-9a-f]{1,4}\b`),
		regexp.MustCompile(`[0-9A-Za-z\]]:\d{2,5}\b|\b54321\b`),
		regexp.MustCompile(`(?i)(?:https?|wss?|stun|turn)://|stun:[a-z0-9.-]+`),
		regexp.MustCompile(`(?i)sentineluser`),
	}
	for label, payload := range map[string]string{
		"borrow_connected":   rfc3339Re.ReplaceAllString(connLine, ""),
		"borrow_ended":       endedLine,
		"owner_close_report": string(ownerRepJSON),
		"owner_attribution":  string(ownerAttrJSON),
		"caller_attribution": string(callerAttrJSON),
		"history_entry":      rfc3339Re.ReplaceAllString(string(fullHistJSON), ""),
		"lendui_snapshot":    rfc3339Re.ReplaceAllString(string(uiSnapJSON), ""),
	} {
		for _, re := range zeroSecretRegexes {
			if m := re.FindString(payload); m != "" {
				t.Fatalf("%s leaked pattern %s match %q in: %s", label, re, m, payload)
			}
		}
	}

	rawHist := string(histBytes)
	for _, needle := range []string{sentinelIPv4, sentinelIPv6, sentinelPort, sentinelUser, sentinelURL, sentinelSTUN} {
		if strings.Contains(rawHist, needle) {
			t.Fatalf("history.jsonl leaked sentinel %q in: %s", needle, rawHist)
		}
		if strings.Contains(lendActiveLine, needle) {
			t.Fatalf("lend_active leaked sentinel %q in: %s", needle, lendActiveLine)
		}
	}
}
