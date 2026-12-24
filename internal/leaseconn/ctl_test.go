package leaseconn

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/route"
	"github.com/loaful/device-slot/internal/tunnel"
)

// The peer is authenticated and can still be wrong: what is not a control
// message ends the lease, and no text of the peer's gets into the error.
func TestMalformedControlMessages(t *testing.T) {
	attr := tunnel.PathAttribution{NegotiateMS: 420, SelectedPair: tunnel.SelectedPairAttribution{
		LocalType: tunnel.CandidateTypeHost, RemoteType: tunnel.CandidateTypeSrflx, Family: tunnel.AddrFamilyIPv4,
	}, FallbackReason: tunnel.FallbackQUICFailed}
	raw, err := json.Marshal(message{Type: msgAttribution, Attribution: &attr})
	if err != nil {
		t.Fatal(err)
	}
	if m, err := decodeCtl(raw); err != nil || *m.Attribution != attr {
		t.Fatalf("decodeCtl = (%+v, %v), want the attribution", m, err)
	}
	const text = "PEER-TEXT-198.51.100.1"
	const pair = `"selected_pair":{"local_type":"host","remote_type":"host","family":"ipv4"}`
	for name, raw := range map[string]string{
		"not json":            text,
		"no type":             `{}`,
		"unknown type":        `{"type":"` + text + `"}`,
		"unknown field":       `{"type":"alive","` + text + `":1}`,
		"second value":        `{"type":"alive"} {"type":"alive"}`,
		"no attribution":      `{"type":"attribution"}`,
		"address inside":      `{"type":"attribution","attribution":{"ip":"` + text + `",` + pair + `}}`,
		"reason not ours":     `{"type":"attribution","attribution":{"fallback_reason":"` + text + `",` + pair + `}}`,
		"family not ours":     `{"type":"attribution","attribution":{"selected_pair":{"local_type":"host","remote_type":"host","family":"` + text + `"}}}`,
		"negative time":       `{"type":"attribution","attribution":{"negotiate_ms":-5,` + pair + `}}`,
		"too many candidates": `{"type":"attribution","attribution":{"candidates":{"collected":{"ipv4":{"host":9999}}},` + pair + `}}`,
		"stop of no lease":    `{"type":"owner_revoked","fence":1}`,
		"stop of no fence":    `{"type":"owner_revoked","lease_id":"sl-1"}`,
		"cause not ours":      `{"type":"owner_revoked","lease_id":"sl-1","fence":1,"cause":"` + text + `"}`,
		"phase not ours":      `{"type":"boot_phase","boot_phase":"` + text + `"}`,
	} {
		_, err := decodeCtl([]byte(raw))
		if err == nil || envelope.As(err).Code != envelope.CodeTicketInvalid {
			t.Errorf("%s: err = %v, want ticket_invalid", name, err)
		} else if strings.Contains(err.Error(), text) {
			t.Errorf("%s: the error repeats the peer: %v", name, err)
		}
	}
}

// A message about another lease, another fence or in the wrong direction ends
// nothing.
func TestTerminalMessageOfAnotherLease(t *testing.T) {
	t.Parallel()
	p := newPair(t, lend.TransportDirect, nil)
	p.add(t, newWire(tunnel.PathDirectLAN))
	p.connect(t)
	go echo(p.host)
	id, fence := p.host.cfg.Ticket.LeaseID, p.host.cfg.Ticket.Fence
	for _, m := range []message{
		{Type: msgOwnerRevoked, LeaseID: id + "x", Fence: fence},
		{Type: msgOwnerRevoked, LeaseID: id, Fence: fence + 1},
		{Type: msgCallerReleased, LeaseID: id, Fence: fence},
		{Type: msgTerminalAck, LeaseID: id, Fence: fence + 1},
	} {
		if err := p.host.sendCtl(m); err != nil {
			t.Fatal(err)
		}
	}
	st, err := p.caller.OpenStream(t.Context(), route.Interactive)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for range 10 { // well after the four arrived
		if _, err := st.Write([]byte("still here")); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(st, make([]byte, 10)); err != nil {
			t.Fatal(err)
		}
	}
	if n, ok := p.caller.TerminalNotice(); ok {
		t.Fatalf("the Caller took %+v for the end of its lease", n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := p.host.SendTerminal(ctx, msgOwnerRevoked, ""); err != nil {
		t.Fatalf("the right one was not confirmed: %v", err)
	}
}
