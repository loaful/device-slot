// Package envscrub clears third-party transport debug environment variables
// (such as quic-go's QUIC_GO_LOG_LEVEL) before those packages run init(),
// guaranteeing that stderr remains strictly owned by internal/envelope with
// zero unredacted peer addresses or plain-text library warnings (spec §11).
package envscrub

import "os"

func init() {
	_ = os.Unsetenv("QUIC_GO_LOG_LEVEL")
}
