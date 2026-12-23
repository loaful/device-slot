module github.com/loaful/device-slot

go 1.27.4

require (
	github.com/coder/websocket v1.8.15
	github.com/pion/ice/v4 v4.4.10
	github.com/pion/logging v0.2.4
	github.com/pion/stun/v4 v4.0.1
	github.com/pion/transport/v5 v5.1.5
	github.com/pion/turn/v5 v5.1.2
	github.com/quic-go/quic-go v0.67.0
	github.com/xtaci/smux v1.5.62
	golang.org/x/sys v0.50.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/pion/dtls/v3 v3.1.9 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/puzpuzpuz/xsync/v4 v4.5.0 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/net v0.64.0 // indirect
	golang.org/x/time v0.14.0 // indirect
)

// Upstream plus third_party/quic-go.patch; scripts/check-quic-patch.sh proves it.
replace github.com/quic-go/quic-go => ./third_party/quic-go
