package lendui_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/lendui"
	"github.com/loaful/device-slot/internal/tunnel"
)

func TestLendUITurnUDPPathAndTurnUnreachableSnapshot(t *testing.T) {
	srv, err := lendui.Start(lendui.Config{Prompt: samplePrompt()})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	tok := exchangeBoot(t, client, srv, extractBootFromURL(t, launchURL, srv.Host()))

	now := time.Now().UTC()
	ownerAttr := &lend.PathAttribution{
		NegotiateMS:     2180,
		DirectAttemptMS: 2150,
		Candidates: tunnel.CandidateCounts{
			Collected: tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1, Srflx: 1, Relay: 1}},
			Sent:      tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1, Srflx: 1, Relay: 1}},
			Accepted:  tunnel.CandidateFamilyCounts{IPv4: tunnel.CandidateTypeCounts{Host: 1, Srflx: 1}},
		},
		SelectedPair: tunnel.SelectedPairAttribution{
			LocalType:  tunnel.CandidateTypeRelay,
			RemoteType: tunnel.CandidateTypeSrflx,
			Family:     tunnel.AddrFamilyIPv4,
		},
	}
	srv.SetActive(lend.ActiveLendInfo{
		LeaseID:          "sl-turn-ui-1",
		Serial:           "R3CT100001",
		Model:            "Pixel_9",
		Fence:            9,
		Rights:           lend.RightsDebug,
		CallerFP:         "abcd1234ef567890",
		Broker:           "https://relay.example.com/slot",
		Path:             string(tunnel.PathTurnUDP),
		OwnerAttribution: ownerAttr,
		StartedAt:        now,
		ExpiresAt:        now.Add(15 * time.Minute),
	}, lendui.KeepAwakeOff)

	req, _ := http.NewRequest(http.MethodGet, srv.Origin()+"/api/state", nil)
	req.Header.Set(lendui.HeaderSessionToken, tok)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var snap lendui.StateSnapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if snap.Active == nil || snap.Active.Path != "turn_udp" {
		t.Fatalf("active snapshot path = %+v, want turn_udp", snap.Active)
	}
	if snap.Active.OwnerAttribution == nil || snap.Active.OwnerAttribution.Candidates.Collected.IPv4.Relay != 1 {
		t.Fatalf("active snapshot missing relay candidate count: %+v", snap.Active.OwnerAttribution)
	}

	// Verify embedded app.js allowlists turn_udp and turn_unreachable.
	jsResp, err := client.Get(srv.Origin() + "/app.js")
	if err != nil {
		t.Fatal(err)
	}
	defer jsResp.Body.Close()
	buf := new(strings.Builder)
	tmp := make([]byte, 4096)
	for {
		n, rerr := jsResp.Body.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if rerr != nil {
			break
		}
	}
	jsText := buf.String()
	if !strings.Contains(jsText, "turn_udp: true") || !strings.Contains(jsText, "turn_unreachable: true") {
		t.Fatal("embedded app.js missing turn_udp or turn_unreachable enum entries")
	}
}
