package ioshost

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/loaful/device-slot/internal/screen"
)

// fmp4Reader takes H.264 frames out of the fragmented MP4 that sim-video writes:
// one track, a moov before the first frame and wherever the format changes, then
// one moof and one mdat for each frame.
type fmp4Reader struct {
	r             *bufio.Reader
	width, height uint32
	config        []byte // SPS and PPS that no frame has taken yet
}

const (
	maxFMP4Header = 64 << 10
	maxFMP4Frame  = 8 << 20
)

var errFMP4 = errors.New("malformed fragmented MP4")

func newFMP4Reader(r io.Reader) *fmp4Reader {
	return &fmp4Reader{r: bufio.NewReaderSize(r, 64<<10)}
}

func (m *fmp4Reader) next() (screen.EncodedFrame, error) {
	var f screen.EncodedFrame
	timed := false
	for {
		kind, body, err := m.box()
		if err != nil {
			return f, err
		}
		switch kind {
		case "moov":
			if err := m.format(body); err != nil {
				return f, err
			}
		case "moof":
			if f.PTS, f.Key, err = fragment(body); err != nil {
				return f, err
			}
			timed = true
		case "mdat":
			if !timed || m.width == 0 {
				return f, fmt.Errorf("%w: a frame without a header", errFMP4)
			}
			if err := annexB(body); err != nil {
				return f, err
			}
			f.Width, f.Height, f.Data = m.width, m.height, body
			if f.Key {
				f.Config, m.config = m.config, nil
			}
			return f, nil
		}
	}
}

func (m *fmp4Reader) box() (kind string, body []byte, err error) {
	var head [8]byte
	if _, err := io.ReadFull(m.r, head[:]); err != nil {
		return "", nil, err
	}
	kind = string(head[4:])
	n, limit := int64(binary.BigEndian.Uint32(head[:]))-8, int64(maxFMP4Header)
	if kind == "mdat" {
		limit = maxFMP4Frame
	}
	if n < 0 || n > limit {
		return "", nil, fmt.Errorf("%w: a box of %d bytes", errFMP4, n)
	}
	body = make([]byte, n)
	_, err = io.ReadFull(m.r, body)
	return kind, body, err
}

// format reads the picture size and the parameter sets of the avc1 entry.
func (m *fmp4Reader) format(moov []byte) error {
	b := moov
	for _, kind := range []string{"trak", "mdia", "minf", "stbl", "stsd"} {
		if b = child(b, kind); b == nil {
			return fmt.Errorf("%w: no %s", errFMP4, kind)
		}
	}
	const stsdHead, avc1Head = 8, 78
	if len(b) < stsdHead {
		return errFMP4
	}
	avc1 := child(b[stsdHead:], "avc1")
	if len(avc1) < avc1Head {
		return fmt.Errorf("%w: the picture is not H.264", errFMP4)
	}
	c := child(avc1[avc1Head:], "avcC")
	if len(c) < 7 || c[4]&3 != 3 { // lengths of 4 bytes, as annexB needs
		return fmt.Errorf("%w: avcC", errFMP4)
	}
	var config []byte
	sets, n := c[6:], int(c[5]&31)
	for pps := range 2 {
		if pps == 1 {
			if len(sets) == 0 {
				return fmt.Errorf("%w: no PPS", errFMP4)
			}
			n, sets = int(sets[0]), sets[1:]
		}
		for range n {
			if len(sets) < 2 || len(sets)-2 < int(binary.BigEndian.Uint16(sets)) {
				return fmt.Errorf("%w: a parameter set is cut off", errFMP4)
			}
			end := 2 + int(binary.BigEndian.Uint16(sets))
			config = append(append(config, 0, 0, 0, 1), sets[2:end]...)
			sets = sets[end:]
		}
	}
	m.width, m.height = uint32(binary.BigEndian.Uint16(avc1[24:])), uint32(binary.BigEndian.Uint16(avc1[26:]))
	if m.width == 0 || m.height == 0 || len(config) == 0 {
		return fmt.Errorf("%w: an empty format", errFMP4)
	}
	m.config = config
	return nil
}

// fragment reads the time of a frame, in microseconds, and whether it is a
// keyframe.
func fragment(moof []byte) (pts uint64, key bool, err error) {
	traf := child(moof, "traf")
	tfdt, trun := child(traf, "tfdt"), child(traf, "trun")
	if len(tfdt) < 12 || tfdt[0] != 1 || len(trun) < 8 {
		return 0, false, fmt.Errorf("%w: moof", errFMP4)
	}
	const dataOffset, firstFlags, duration, size, flags = 0x1, 0x4, 0x100, 0x200, 0x400
	has, at := binary.BigEndian.Uint32(trun), 8
	for _, field := range []uint32{dataOffset, firstFlags, duration, size} {
		if has&field != 0 && (field != firstFlags || has&flags != 0) {
			at += 4
		}
	}
	if has&(firstFlags|flags) == 0 || len(trun) < at+4 {
		return 0, false, fmt.Errorf("%w: a frame without flags", errFMP4)
	}
	if has&flags == 0 {
		at = 8 + 4*int(has&dataOffset)
	}
	const notSync = 1 << 16
	// The timescale is 90 kHz.
	return binary.BigEndian.Uint64(tfdt[4:]) * 100 / 9, binary.BigEndian.Uint32(trun[at:])&notSync == 0, nil
}

// child is the body of the first box of kind in b, nil when there is none.
func child(b []byte, kind string) []byte {
	for len(b) >= 8 {
		n := binary.BigEndian.Uint32(b)
		if n < 8 || uint64(n) > uint64(len(b)) {
			return nil
		}
		if string(b[4:8]) == kind {
			return b[8:n]
		}
		b = b[n:]
	}
	return nil
}

// annexB turns the length before each unit of a frame into a start code.
func annexB(b []byte) error {
	for len(b) > 0 {
		if len(b) < 4 || uint64(binary.BigEndian.Uint32(b)) > uint64(len(b)-4) {
			return fmt.Errorf("%w: a unit is cut off", errFMP4)
		}
		n := binary.BigEndian.Uint32(b)
		copy(b, []byte{0, 0, 0, 1})
		b = b[4+n:]
	}
	return nil
}
