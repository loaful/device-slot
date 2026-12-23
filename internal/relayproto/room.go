package relayproto

import (
	"crypto/sha256"
	"encoding/hex"
)

// The lease room (`GET <prefix>/v1/room`, a WebSocket upgrade) carries the
// packets of one lease while no direct route does:
//
//	?name=<room name>&role=caller|host&lane=interactive|picture|bulk
//	Authorization: Bearer <own role token>
//	Device-Slot-Peer: <hash of the other role's token>
//
// The query holds exactly these three keys, once each. A role token is 32
// random bytes; the token, its hash, and the room name travel as 64 lowercase
// hex digits. A token never stands in the URL. The name proves itself: a
// broker recomputes it from the token and the peer hash, so nothing is
// registered beforehand and nobody without a role token can take a seat.
//
// Each role holds at most one socket per lane, and a newer join replaces it.
// A binary message goes to the other role's socket on the same lane, in order
// and unread; with no such socket it is dropped, but still counted. The
// Cloudflare Worker implements the same contract (deploy/cf-broker/src/room.ts);
// internal/broker/testdata/room_cases.json drives both.
const (
	RoomLaneInteractive = "interactive"
	RoomLanePicture     = "picture"
	RoomLaneBulk        = "bulk"

	// RoomPeerHeader carries the hash of the other role's token.
	RoomPeerHeader = "Device-Slot-Peer"

	// RoomTokenBytes is the size of a role token before hex encoding.
	RoomTokenBytes = 32

	// RoomCloseReplaced is the close code of a socket whose role joined the
	// same lane again. Its owner must not dial again because of it.
	RoomCloseReplaced = 4001
)

// RoomTokenHash returns the hash a peer shows in place of token.
func RoomTokenHash(token [RoomTokenBytes]byte) [sha256.Size]byte {
	return sha256.Sum256(token[:])
}

// RoomName returns the room name bound to both role tokens:
// SHA-256(SHA-256(caller token) + SHA-256(host token)), over raw bytes.
func RoomName(callerHash, hostHash [sha256.Size]byte) string {
	sum := sha256.Sum256(append(callerHash[:], hostHash[:]...))
	return hex.EncodeToString(sum[:])
}
