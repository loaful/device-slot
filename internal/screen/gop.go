package screen

import (
	"bytes"
	"time"
)

// MaxGOPCacheBytes is the strict contiguous GOP cache ceiling (v0.5.0 spec §3.2 step 6).
const MaxGOPCacheBytes = 2 * 1024 * 1024

// CachedFrame is one contiguous H.264 Annex-B frame in the current epoch's GOP.
type CachedFrame struct {
	Epoch      uint32
	Seq        uint64
	PTS        uint64
	KeyFrame   bool
	CapturedAt time.Time
	AnnexB     []byte
}

// GOPCache tracks the active epoch, current-epoch SPS/PPS config, and a
// contiguous bounded GOP (<= MaxGOPCacheBytes) starting at the latest IDR.
//
// Invariants (v0.5.0 spec §3.2 step 6):
//   - Epoch advances on session meta, dimension changes, and config changes.
//   - Every forwarded keyframe has current-epoch SPS/PPS prepended.
//   - Cache is strictly contiguous: overflow (> 2 MiB), gap, or epoch change
//     invalidates it so an old IDR is never replayed ahead of mismatched deltas.
type GOPCache struct {
	maxBytes int

	epoch      uint32
	width      uint32
	height     uint32
	nextSeq    uint64
	config     []byte
	hadFrame   bool
	frames     []CachedFrame
	cacheBytes int
	valid      bool
}

// NewGOPCache constructs a GOPCache initialized with startup epoch 1 and
// initial display dimensions.
func NewGOPCache(width, height uint32, maxBytes int) *GOPCache {
	if maxBytes <= 0 || maxBytes > MaxGOPCacheBytes {
		maxBytes = MaxGOPCacheBytes
	}
	return &GOPCache{
		maxBytes: maxBytes,
		epoch:    1,
		width:    width,
		height:   height,
	}
}

// State returns current (epoch, width, height).
func (g *GOPCache) State() (epoch, width, height uint32) {
	return g.epoch, g.width, g.height
}

// OnSessionMeta handles a scrcpy v5 session meta packet (restart or resize).
// It always advances epoch, updates dimensions, and invalidates config & GOP.
func (g *GOPCache) OnSessionMeta(width, height uint32) uint32 {
	g.epoch++
	g.width = width
	g.height = height
	g.config = nil
	g.hadFrame = false
	g.invalidate()
	return g.epoch
}

// OnConfig records current-epoch SPS/PPS Annex-B bytes. If config changed
// mid-epoch after frames were already emitted, epoch advances automatically.
func (g *GOPCache) OnConfig(data []byte) (epoch uint32, epochChanged bool, seq uint64) {
	cp := make([]byte, len(data))
	copy(cp, data)
	if g.hadFrame && len(g.config) > 0 && !bytes.Equal(g.config, cp) {
		g.epoch++
		g.hadFrame = false
		epochChanged = true
	}
	g.config = cp
	g.invalidate()
	g.nextSeq++
	return g.epoch, epochChanged, g.nextSeq
}

// OnFrame ingests one encoded video frame (keyframe or delta) at captureTime.
// Returns (frame, accepted): accepted is false when no current-epoch config
// exists yet (caller should trigger rate-limited RESET_VIDEO and drop).
func (g *GOPCache) OnFrame(pts uint64, keyFrame bool, payload []byte, now time.Time) (CachedFrame, bool) {
	if len(g.config) == 0 {
		g.invalidate()
		return CachedFrame{}, false
	}

	g.nextSeq++
	seq := g.nextSeq
	g.hadFrame = true

	var annexB []byte
	if keyFrame {
		annexB = prependConfig(g.config, payload)
	} else {
		annexB = make([]byte, len(payload))
		copy(annexB, payload)
	}

	frame := CachedFrame{
		Epoch:      g.epoch,
		Seq:        seq,
		PTS:        pts,
		KeyFrame:   keyFrame,
		CapturedAt: now,
		AnnexB:     annexB,
	}

	if keyFrame {
		// Start a brand-new contiguous GOP rooted at this IDR.
		if len(annexB) <= g.maxBytes {
			g.frames = []CachedFrame{frame}
			g.cacheBytes = len(annexB)
			g.valid = true
		} else {
			g.invalidate()
		}
		return frame, true
	}

	// Delta frame: append only if cache is currently valid and contiguous and
	// stays within maxBytes. Otherwise invalidate so we never serve a gapped GOP.
	if g.valid {
		if g.cacheBytes+len(annexB) <= g.maxBytes {
			g.frames = append(g.frames, frame)
			g.cacheBytes += len(annexB)
		} else {
			g.invalidate()
		}
	}
	return frame, true
}

// Invalidate marks the GOP cache invalid (e.g. on discontinuity).
func (g *GOPCache) Invalidate() {
	g.invalidate()
}

func (g *GOPCache) invalidate() {
	g.frames = nil
	g.cacheBytes = 0
	g.valid = false
}

// Snapshot returns a copy of the current-epoch contiguous GOP when valid.
// The first frame is always a keyframe with current-epoch SPS/PPS prepended.
func (g *GOPCache) Snapshot() (epoch, width, height uint32, frames []CachedFrame, valid bool) {
	if !g.valid || len(g.frames) == 0 || !g.frames[0].KeyFrame || g.frames[0].Epoch != g.epoch {
		return g.epoch, g.width, g.height, nil, false
	}
	out := make([]CachedFrame, len(g.frames))
	copy(out, g.frames)
	return g.epoch, g.width, g.height, out, true
}

// Config returns a copy of the current-epoch SPS/PPS config bytes, or nil.
func (g *GOPCache) Config() []byte {
	if len(g.config) == 0 {
		return nil
	}
	cp := make([]byte, len(g.config))
	copy(cp, g.config)
	return cp
}

// prependConfig ensures every forwarded keyframe starts with the cached
// current-epoch SPS/PPS Annex-B config bytes.
func prependConfig(cfg, idr []byte) []byte {
	if len(cfg) == 0 {
		out := make([]byte, len(idr))
		copy(out, idr)
		return out
	}
	if bytes.HasPrefix(idr, cfg) {
		out := make([]byte, len(idr))
		copy(out, idr)
		return out
	}
	out := make([]byte, len(cfg)+len(idr))
	copy(out, cfg)
	copy(out[len(cfg):], idr)
	return out
}
