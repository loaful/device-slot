package ioshost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/loaful/device-slot/internal/ios"
	"github.com/loaful/device-slot/internal/screen"
	"github.com/loaful/device-slot/internal/tunnel"
	"github.com/loaful/device-slot/internal/wda"
)

const (
	// helperAnswer bounds the video helper's work on one picture, which takes some
	// milliseconds. The first one waits for the encoder to start, up to a second
	// and longer on a busy Mac: the screen gives up on it by itself then.
	helperAnswer = 5 * time.Second
	helperFirst  = 15 * time.Second
	// What a record of the helper may hold: it is no H.264 above that.
	helperMaxConfig = 4 << 10
	helperMaxFrame  = 4 << 20
)

// wdaVideo makes H.264 of WebDriverAgent's pictures with the video helper of
// internal/ios: a phone has no other way to its screen.
type wdaVideo struct {
	wda    screen.WDA
	sid    string
	helper string // its path
	procs  *ios.ProcessTracker
}

// phoneVideo is the encoder of a physical iPhone whose WebDriverAgent is w, nil
// without the video helper, which `lend setup --ios` builds.
func phoneVideo(p wdaLaunchParams, w screen.WDA, sid string, procs *ios.ProcessTracker) screen.VideoSource {
	helper := ios.FindVideoHelper(p.stateDir)
	if p.target.IsSimulator || helper == "" {
		return nil
	}
	return wdaVideo{wda: w, sid: sid, helper: helper, procs: procs}
}

// Pairs: WebDriverAgent has one stream of pictures.
func (v wdaVideo) Pairs() bool { return false }

func (v wdaVideo) Start(ctx context.Context, opt screen.EncoderOptions) (screen.VideoEncoder, error) {
	if err := v.applySettings(ctx, opt); err != nil {
		return nil, videoFailed(fmt.Errorf("WebDriverAgent's picture settings: %w", err))
	}
	proc, err := ios.StartPiped(v.procs, v.helper, []string{strconv.Itoa(opt.VideoBitRate), strconv.Itoa(opt.MaxFPS), strconv.Itoa(opt.MaxSize)}, nil)
	if err != nil {
		return nil, videoFailed(err)
	}
	e := &wdaEncoder{
		proc:   proc,
		pause:  time.Second / time.Duration(opt.MaxFPS),
		frames: make(chan screen.EncodedFrame),
		wake:   make(chan struct{}, 1),
		over:   make(chan struct{}),
	}
	run, cancel := context.WithCancelCause(context.Background())
	e.cancel = cancel
	go e.run(run, v.wda)
	if ctx.Err() != nil {
		e.Close()
		return nil, ctx.Err()
	}
	return e, nil
}

// applySettings asks WebDriverAgent for as many pictures as are encoded, of the
// scale that the MJPEG of the same tier has. The helper makes them smaller where
// they are above MaxSize.
func (v wdaVideo) applySettings(ctx context.Context, opt screen.EncoderOptions) error {
	path := tunnel.PathDirectLAN
	if opt.MaxSize <= screen.DefaultsForPath(screen.PathRelay).MaxSize {
		path = tunnel.PathRelay
	}
	set := wda.PresetForPath(path)
	set.Framerate = opt.MaxFPS
	err := v.wda.ApplyMJPEGSettings(ctx, v.sid, set)
	if err != nil {
		select {
		case <-time.After(50 * time.Millisecond):
			err = v.wda.ApplyMJPEGSettings(ctx, v.sid, set)
		case <-ctx.Done():
		}
	}
	return err
}

func videoFailed(err error) *screen.VideoError {
	return &screen.VideoError{Reason: screen.FallbackVideoFailed, Err: err}
}

var errEncoderClosed = errors.New("the encoder was closed")

// wdaEncoder has one picture at the helper at a time and keeps only the newest
// of those that come meanwhile, so a slow helper shows fewer of them and none
// late.
type wdaEncoder struct {
	proc   *ios.Piped
	pause  time.Duration // from one picture to the next
	cancel context.CancelCauseFunc
	frames chan screen.EncodedFrame
	wake   chan struct{}
	over   chan struct{} // everything has ended, err says why
	err    error

	mu   sync.Mutex
	pic  []byte // the newest picture
	owed bool   // no frame shows it yet
	key  bool   // a keyframe was asked for
}

func (e *wdaEncoder) Next() (screen.EncodedFrame, error) {
	select {
	case f := <-e.frames:
		return f, nil
	case <-e.over:
		return screen.EncodedFrame{}, e.err
	}
}

func (e *wdaEncoder) KeyFrame() {
	e.mu.Lock()
	e.key = true
	e.mu.Unlock()
	e.signal()
}

// show makes pic the newest picture. WebDriverAgent sends the same one again for
// as long as the screen is still.
func (e *wdaEncoder) show(pic []byte) {
	e.mu.Lock()
	changed := !bytes.Equal(pic, e.pic)
	if changed {
		e.pic, e.owed = bytes.Clone(pic), true
	}
	e.mu.Unlock()
	if changed {
		e.signal()
	}
}

func (e *wdaEncoder) signal() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// due returns the picture that is to be encoded now, and whether as a keyframe,
// or no picture.
func (e *wdaEncoder) due() (pic []byte, key bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pic == nil || !e.owed && !e.key {
		return nil, false
	}
	key = e.key
	e.owed, e.key = false, false
	return e.pic, key
}

func (e *wdaEncoder) Close() {
	e.cancel(errEncoderClosed)
	<-e.over
}

// run ends the helper and the reading of WebDriverAgent's pictures with ctx, and
// ctx when one of them ends.
func (e *wdaEncoder) run(ctx context.Context, w screen.WDA) {
	context.AfterFunc(ctx, e.proc.Close)
	read := make(chan struct{})
	go func() {
		defer close(read)
		err := w.StreamMJPEG(ctx, func(f wda.JPEGFrame) bool {
			e.show(f.Data)
			return ctx.Err() == nil
		})
		if err == nil {
			err = io.EOF
		}
		e.cancel(fmt.Errorf("WebDriverAgent's pictures: %w", err))
	}()
	e.cancel(e.encode(ctx))
	e.proc.Close()
	<-read
	err := context.Cause(ctx)
	if said := e.proc.Stderr(); said != "" {
		err = fmt.Errorf("%w: %s", err, said)
	}
	e.err = videoFailed(err)
	close(e.over)
}

func (e *wdaEncoder) encode(ctx context.Context) error {
	answers, within := bufio.NewReaderSize(e.proc.Stdout, 64<<10), helperFirst
	for {
		pic, key := e.due()
		if pic == nil {
			select {
			case <-e.wake:
				continue
			case <-e.proc.Done():
				return errors.New("the video helper ended")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		f, err := e.ask(answers, pic, key, within)
		if err != nil {
			return fmt.Errorf("the video helper: %w", err)
		}
		within = helperAnswer
		if len(f.Data) == 0 {
			// Dropped to keep the bit rate. It is still owed: it may be the last
			// one before the screen is still.
			e.mu.Lock()
			e.owed, e.key = true, e.key || key
			e.mu.Unlock()
			select {
			case <-time.After(e.pause):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case e.frames <- f:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ask has the helper encode pic, in the records of videohelper/main.swift.
func (e *wdaEncoder) ask(answers io.Reader, pic []byte, key bool, within time.Duration) (screen.EncodedFrame, error) {
	// Its stdin has no deadline, so one that hangs is ended.
	hung := time.AfterFunc(within, func() { e.cancel(fmt.Errorf("the video helper: no answer within %v", within)) })
	defer hung.Stop()

	var f screen.EncodedFrame
	head := make([]byte, 5, 5+len(pic))
	if key {
		head[0] = 1
	}
	binary.BigEndian.PutUint32(head[1:], uint32(len(pic)))
	if _, err := e.proc.Stdin.Write(append(head, pic...)); err != nil {
		return f, err
	}
	var size struct {
		Config, Data  uint32
		Width, Height uint16
	}
	if err := binary.Read(answers, binary.BigEndian, &size); err != nil {
		return f, err
	}
	if size.Config > helperMaxConfig || size.Data > helperMaxFrame || size.Width == 0 || size.Height == 0 {
		return f, fmt.Errorf("no record: %+v", size)
	}
	body := make([]byte, size.Config+size.Data)
	if _, err := io.ReadFull(answers, body); err != nil {
		return f, err
	}
	f.Width, f.Height = uint32(size.Width), uint32(size.Height)
	f.PTS = uint64(time.Now().UnixMicro())
	if size.Config > 0 {
		f.Key, f.Config = true, body[:size.Config:size.Config]
	}
	f.Data = body[size.Config:]
	return f, nil
}
