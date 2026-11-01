package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/Kumarsujay03/pairdesk/internal/input"
	"github.com/Kumarsujay03/pairdesk/internal/p2p"
	"github.com/Kumarsujay03/pairdesk/internal/screen"
)

// Default host screen size when the portal does not report one.
const (
	defaultScreenW int32 = 1920
	defaultScreenH int32 = 1080
)

// startCapture begins screen capture on the host and wires the track into
// the P2P config so it is part of the answer. It records the captured
// screen size on the session for hostScreen.
func (m *Manager) startCapture(ctx context.Context, s *Session, cfg *p2p.Config) (func(), error) {
	cap, err := screen.StartCapture(ctx, screen.CaptureOptions{Logger: m.log})
	if err != nil {
		return nil, err
	}
	cfg.VideoTrack = cap.Track()
	cfg.VideoSender = func(snd *webrtc.RTPSender) { go cap.HandleRTCP(snd) }
	s.smu.Lock()
	s.screenW, s.screenH = cap.Size()
	s.smu.Unlock()
	return func() { _ = cap.Stop() }, nil
}

// hostScreen runs the host side of a screen session until it ends.
func (m *Manager) hostScreen(ctx context.Context, s *Session, conn *p2p.Conn) {
	if !s.Control {
		<-conn.Done()
		return
	}
	actx, acancel := context.WithTimeout(ctx, 20*time.Second)
	ch, err := conn.AcceptChannel(actx)
	acancel()
	if err != nil {
		s.setReason("no input channel")
		return
	}
	s.smu.Lock()
	w, h := s.screenW, s.screenH
	s.smu.Unlock()
	if w <= 0 || h <= 0 {
		w, h = defaultScreenW, defaultScreenH
	}
	inj, err := input.NewInjector(w, h)
	if err != nil {
		s.setReason("input: " + err.Error())
		m.app.Emit(appNotice(err.Error()))
		return
	}
	defer inj.Close()
	// Tell the viewer how big the screen is so it can scale pointer
	// positions; older visitors never read the channel and ignore this.
	_, _ = ch.Write(screen.EncodeInput(screen.InputEvent{Kind: screen.KindSize, X: w, Y: h}))
	buf := make([]byte, screen.InputEventSize)
	n := 0
	for {
		if _, err := io.ReadFull(ch, buf); err != nil {
			return
		}
		ev, err := screen.DecodeInput(buf)
		if err != nil || ev.Kind == screen.KindSize {
			continue
		}
		n++
		if n%500 == 0 && s.writer != nil {
			_ = s.writer.Input([]byte(fmt.Sprintf("[%d input events]", n)))
		}
		_ = inj.Apply(ev)
	}
}

// runVisitorScreen shows the host's screen in a window and, in control
// mode, forwards the operator's keyboard and pointer input: from the window
// itself when the native viewer can run, from the terminal otherwise.
func (m *Manager) runVisitorScreen(ctx context.Context, s *Session) error {
	if m.TermUI == nil {
		return errors.New("no terminal available")
	}
	trackCh := make(chan *webrtc.TrackRemote, 1)
	s.conn.OnTrack(func(t *webrtc.TrackRemote) {
		select {
		case trackCh <- t:
		default:
		}
	})
	var track *webrtc.TrackRemote
	select {
	case track = <-trackCh:
	case <-time.After(20 * time.Second):
		return errors.New("no video from host")
	case <-s.conn.Done():
		return errors.New("connection closed")
	case <-ctx.Done():
		return ctx.Err()
	}
	var inputCh p2p.Channel
	if s.Control {
		var err error
		inputCh, err = s.conn.OpenChannel(ctx, "input", true)
		if err != nil {
			return err
		}
		go m.expire(ctx, s, controlExpiry)
	}
	w, err := m.newWriter(s, "visitor")
	if err == nil {
		s.writer = w
	}
	return m.TermUI(func(stdin io.Reader, stdout io.Writer) error {
		mode := "viewing"
		if s.Control {
			mode = "controlling"
		}
		native := screen.HelperError() == nil
		fmt.Fprintf(stdout, "\r\n\x1b[36m● %s %s's screen in a separate window", mode, s.Peer.Username)
		if native {
			if s.Control {
				fmt.Fprintf(stdout, " · your mouse and keyboard act there")
			}
			fmt.Fprintf(stdout, " · close it or press ctrl+alt+q in it to end\x1b[0m\r\n")
		} else {
			fmt.Fprintf(stdout, " · ctrl+] then q to end")
			if s.Control {
				fmt.Fprintf(stdout, " · ctrl+] p toggles pointer mode")
			}
			fmt.Fprintf(stdout, "\x1b[0m\r\n\x1b[33m  the window has no input hooks on this machine (%s)\r\n  for mouse and keyboard pass-through: %s\x1b[0m\r\n", shortReason(screen.HelperError()), screen.HelperPackages)
		}
		var onInput func(screen.InputEvent)
		if inputCh != nil {
			onInput = func(ev screen.InputEvent) { _, _ = inputCh.Write(screen.EncodeInput(ev)) }
		}
		title := "PairDesk · " + s.Peer.Username + " · " + mode
		v, err := screen.StartViewer(ctx, track, screen.ViewerOptions{Title: title, Logger: m.log, Control: s.Control, OnInput: onInput})
		if err != nil {
			return err
		}
		defer v.Stop()
		if inputCh != nil {
			// The host announces its screen size on the channel; apply it
			// whenever it arrives.
			go func() {
				buf := make([]byte, screen.InputEventSize)
				for {
					if _, err := io.ReadFull(inputCh, buf); err != nil {
						return
					}
					if ev, err := screen.DecodeInput(buf); err == nil && ev.Kind == screen.KindSize {
						v.SetHostSize(ev.X, ev.Y)
					}
				}
			}()
		}
		errc := make(chan error, 1)
		go func() {
			if onInput != nil && !v.Native() {
				errc <- screen.ReadTerminalInput(ctx, stdin, onInput)
				return
			}
			// Wait for ctrl+] q in the terminal; the window has its own exit.
			b := make([]byte, 1)
			esc := false
			for {
				if _, err := stdin.Read(b); err != nil {
					errc <- err
					return
				}
				if esc && b[0] == 'q' {
					errc <- nil
					return
				}
				esc = b[0] == 0x1d
			}
		}()
		select {
		case err := <-errc:
			if errors.Is(err, screen.ErrExitRequested) {
				return nil
			}
			return err
		case <-v.Done():
			return v.Err()
		case <-s.conn.Done():
			return nil
		case <-ctx.Done():
			return nil
		}
	})
}
