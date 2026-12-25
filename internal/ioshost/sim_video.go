package ioshost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
)

// simVideo makes the picture of a simulator with sim-video, which encodes what
// changes on its display and sends nothing while nothing does. It opens no
// socket: frames come on its stdout, requests for a keyframe go to its stdin.
type simVideo struct {
	path    string
	target  ios.Target
	tracker *ios.ProcessTracker
	display func(ctx context.Context) (w, h int, err error)
	alive   func() bool // the simulator runs; sim-video does not notice its end

	mu   sync.Mutex
	long int // side of the display in pixels, 0: not read yet
}

var _ screen.VideoSource = (*simVideo)(nil)

// ScreenCodec is what the picture of a device will be, and why it is not H.264.
func ScreenCodec(stateDir string, getenv func(string) string, simulator bool) (codec, fallback string) {
	if simulator && ios.FindSimVideo(stateDir, getenv) != "" {
		return screen.CodecH264, ""
	}
	return screen.CodecMJPEG, screen.FallbackVideoMissing
}

// Pairs: two of them share a display without slowing each other down.
func (s *simVideo) Pairs() bool { return true }

func (s *simVideo) Start(ctx context.Context, opt screen.EncoderOptions) (screen.VideoEncoder, error) {
	long, err := s.longSide(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{
		"stream", "--set", s.target.DeviceSet, "--udid", s.target.UDID, "--transport", "fmp4",
		"--avg-bitrate", strconv.Itoa(opt.VideoBitRate), "--key-frame-rate", "60",
	}
	if opt.MaxSize > 0 && opt.MaxSize < long {
		args = append(args, "--scale", strconv.FormatFloat(float64(opt.MaxSize)/float64(long), 'f', 4, 64))
	}
	p, err := ios.StartPiped(s.tracker, s.path, args, nil)
	if err != nil {
		return nil, err
	}
	e := &simEncoder{p: p, pace: newPacer(opt.MaxFPS, p.Signal)}
	e.frames = newFMP4Reader(patient{p.Stdout, s.alive})
	return e, nil
}

func (s *simVideo) longSide(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.long == 0 {
		w, h, err := s.display(ctx)
		if err != nil {
			return 0, err
		}
		s.long = max(w, h)
	}
	return s.long, nil
}

type simEncoder struct {
	p      *ios.Piped
	frames *fmp4Reader
	pace   *pacer
}

func (e *simEncoder) Next() (screen.EncodedFrame, error) {
	f, err := e.frames.next()
	if err != nil {
		e.Close() // all that it said is there once it is gone
		return f, fmt.Errorf("sim-video: %w: %s", err, e.p.Stderr())
	}
	e.pace.took()
	return f, nil
}

func (e *simEncoder) KeyFrame() {
	_, _ = io.WriteString(e.p.Stdin, `{"method":"force_keyframe"}`+"\n")
	e.pace.wake()
}

func (e *simEncoder) Close() {
	e.pace.stop()
	e.p.Close()
}

// patient reads a pipe that may be silent for as long as alive says that
// something can still come.
type patient struct {
	f     *os.File
	alive func() bool
}

const patience = 2 * time.Second

func (p patient) Read(b []byte) (int, error) {
	for {
		_ = p.f.SetReadDeadline(time.Now().Add(patience))
		n, err := p.f.Read(b)
		if n > 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		if !p.alive() {
			return 0, errors.New("the simulator has ended")
		}
	}
}

// fullRate is what sim-video makes of a display that changes all the time.
const fullRate = 60

// pacer keeps sim-video to a lower rate: it stops the process after a frame and
// lets it go on when the next one is due, which then shows the display as it is
// at that time. sim-video's own ways are worse: with --fps it also encodes a
// display that is still, and when it is read slowly it keeps some 4 frames
// waiting, 170 to 270 ms.
type pacer struct {
	every  time.Duration // 0: at full rate
	signal func(os.Signal)

	mu   sync.Mutex
	due  time.Time
	next *time.Timer
	over bool
}

func newPacer(fps int, signal func(os.Signal)) *pacer {
	p := &pacer{signal: signal}
	if fps > 0 && fps < fullRate {
		p.every = time.Second / time.Duration(fps)
		p.next = time.AfterFunc(time.Hour, p.wake)
		p.next.Stop()
	}
	return p
}

// took says that a frame has come.
func (p *pacer) took() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.every == 0 || p.over {
		return
	}
	now := time.Now()
	if p.due = p.due.Add(p.every); p.due.Before(now) {
		p.due = now
	}
	if wait := p.due.Sub(now); wait > 0 {
		p.signal(syscall.SIGSTOP)
		p.next.Reset(wait)
	}
}

// wake lets the process go on.
func (p *pacer) wake() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.every != 0 && !p.over {
		p.signal(syscall.SIGCONT)
	}
}

func (p *pacer) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	if p.next != nil {
		p.next.Stop()
	}
}
