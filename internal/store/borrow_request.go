package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
)

// A detached `borrow --detach` request keeps one private record under
// <stateDir>/borrow/requests/<request_id>.json (0600, atomic). The worker
// writes it before it reports ready and rewrites it once with a closed
// terminal outcome before it exits, so a later `borrow wait|status|release
// --request` can tell a denial, an expiry, a capability failure, a release,
// and a worker that died (record without outcome, no live control socket)
// from an id that never existed (no record). It is kept apart from bctl/,
// whose stale-pointer sweep would otherwise erase that difference. The
// record holds no secret: no rid, seed, key, link, or raw device id.

// BorrowRequestVersion is the record schema version.
const BorrowRequestVersion = 1

// BorrowRequestRetention bounds how long ended or abandoned records stay.
const BorrowRequestRetention = 24 * time.Hour

// borrowRequestCap bounds how many records a state root keeps.
const borrowRequestCap = 64

// BorrowOutcome is the closed terminal reason of a detached borrow request.
type BorrowOutcome string

const (
	BorrowOutcomeDenied       BorrowOutcome = "denied"        // the owner refused
	BorrowOutcomeOfferExpired BorrowOutcome = "offer_expired" // nobody answered in time
	BorrowOutcomeUnsupported  BorrowOutcome = "capability_unsupported"
	BorrowOutcomeCancelled    BorrowOutcome = "cancelled"     // released before it went live
	BorrowOutcomeReleased     BorrowOutcome = "released"      // released while live
	BorrowOutcomeEnded        BorrowOutcome = "ended"         // the lease ended on its own (cause says why)
	BorrowOutcomeFailed       BorrowOutcome = "failed"        // another error (code says which)
	BorrowOutcomeUnpublished  BorrowOutcome = "not_published" // the launcher never printed the request
)

// Valid reports whether o is one of the closed outcomes.
func (o BorrowOutcome) Valid() bool {
	switch o {
	case BorrowOutcomeDenied, BorrowOutcomeOfferExpired, BorrowOutcomeUnsupported, BorrowOutcomeCancelled,
		BorrowOutcomeReleased, BorrowOutcomeEnded, BorrowOutcomeFailed, BorrowOutcomeUnpublished:
		return true
	}
	return false
}

// BorrowRequestRecord is the persisted request record.
type BorrowRequestRecord struct {
	Version     int           `json:"version"`
	RequestID   string        `json:"request_id"`
	PID         int           `json:"pid"`
	CreatedUnix int64         `json:"created_unix"`
	Outcome     BorrowOutcome `json:"outcome,omitempty"`
	// Code is the envelope code a failed or refused run ended with.
	Code envelope.Code `json:"code,omitempty"`
	// Cause is the closed tunnel close cause of a lease that went live.
	Cause     string `json:"cause,omitempty"`
	LeaseID   string `json:"lease_id,omitempty"`
	EndedUnix int64  `json:"ended_unix,omitempty"`
}

var borrowRequestIDPattern = regexp.MustCompile(`^br-[0-9a-f]{16}$`)

// ValidBorrowRequestID reports whether id has the worker-minted shape.
func ValidBorrowRequestID(id string) bool { return borrowRequestIDPattern.MatchString(id) }

// BorrowRequestsDir is <stateDir>/borrow/requests.
func BorrowRequestsDir(stateDir string) string { return filepath.Join(stateDir, "borrow", "requests") }

// WriteBorrowRequest writes rec atomically (0600) and prunes records that
// ended, or were created, more than BorrowRequestRetention before now, then
// the oldest beyond the cap.
func WriteBorrowRequest(stateDir string, rec BorrowRequestRecord, now time.Time) error {
	if !ValidBorrowRequestID(rec.RequestID) {
		return envelope.New(envelope.CodeInvalidInput, "invalid borrow request id %q", rec.RequestID)
	}
	if rec.Outcome != "" && !rec.Outcome.Valid() {
		return envelope.New(envelope.CodeInternal, "invalid borrow request outcome %q", rec.Outcome)
	}
	rec.Version = BorrowRequestVersion
	dir := BorrowRequestsDir(stateDir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return envelope.New(envelope.CodeInternal, "create borrow dir: %v", err)
	}
	if err := writeJSONAtomic(dir, rec.RequestID+".json", rec); err != nil {
		return envelope.New(envelope.CodeInternal, "write borrow request %s: %v", rec.RequestID, err)
	}
	pruneBorrowRequests(dir, rec.RequestID, now)
	return nil
}

// ReadBorrowRequest reads the record for id; ok is false when none exists.
func ReadBorrowRequest(stateDir, id string) (BorrowRequestRecord, bool, error) {
	if !ValidBorrowRequestID(id) {
		return BorrowRequestRecord{}, false, envelope.New(envelope.CodeInvalidInput, "invalid borrow request id %q (want br- and 16 hex digits)", id)
	}
	p := filepath.Join(BorrowRequestsDir(stateDir), id+".json")
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return BorrowRequestRecord{}, false, nil
	}
	if err != nil {
		return BorrowRequestRecord{}, false, envelope.New(envelope.CodeInternal, "stat borrow request %s: %v", id, err)
	}
	if !fi.Mode().IsRegular() {
		return BorrowRequestRecord{}, false, envelope.New(envelope.CodeInvalidInput, "borrow request record %s is not a regular file", id)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return BorrowRequestRecord{}, false, envelope.New(envelope.CodeInternal, "read borrow request %s: %v", id, err)
	}
	var rec BorrowRequestRecord
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil || rec.Version != BorrowRequestVersion || rec.RequestID != id || (rec.Outcome != "" && !rec.Outcome.Valid()) {
		return BorrowRequestRecord{}, false, envelope.New(envelope.CodeInternal, "borrow request record %s is malformed", id)
	}
	return rec, true, nil
}

func pruneBorrowRequests(dir, keep string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type aged struct {
		name string
		at   int64
	}
	var all []aged
	cutoff := now.Add(-BorrowRequestRetention).Unix()
	for _, e := range entries {
		name := e.Name()
		id := strings.TrimSuffix(name, ".json")
		if !e.Type().IsRegular() || id == name || !ValidBorrowRequestID(id) || id == keep {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var rec BorrowRequestRecord
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		at := rec.EndedUnix
		if at == 0 {
			at = rec.CreatedUnix
		}
		if at < cutoff {
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		all = append(all, aged{name, at})
	}
	if len(all) < borrowRequestCap {
		return
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at < all[j].at })
	for _, a := range all[:len(all)-borrowRequestCap+1] {
		_ = os.Remove(filepath.Join(dir, a.name))
	}
}
