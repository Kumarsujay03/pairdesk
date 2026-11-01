package screen

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// viewerScript is the GTK/GStreamer viewer helper. It is written to a temp
// file and run with python3 so the Go binary stays cgo-free.
//
//go:embed viewer_gtk.py
var viewerScript string

// HelperPackages is the apt line that installs what the helper needs on
// Debian and Ubuntu; it is shown to the operator when the helper cannot run.
const HelperPackages = "sudo apt install python3-gi gir1.2-gtk-3.0 gir1.2-gstreamer-1.0 gstreamer1.0-gtk3"

// PythonBinary runs the embedded helper.
const PythonBinary = "python3"

const helperProbeTimeout = 10 * time.Second

var (
	helperOnce sync.Once
	helperErr  error
)

// HelperError reports whether the native viewer window can run on this
// machine: nil when python3, PyGObject, GTK 3 and the GStreamer gtksink are
// all present, otherwise an error whose text names what is missing. The
// probe runs once per process.
func HelperError() error {
	helperOnce.Do(func() { helperErr = probeHelper(context.Background()) })
	return helperErr
}

func probeHelper(ctx context.Context) error {
	if _, err := exec.LookPath(PythonBinary); err != nil {
		return fmt.Errorf("%s not found in PATH", PythonBinary)
	}
	path, cleanup, err := writeHelper()
	if err != nil {
		return err
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(ctx, helperProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, PythonBinary, "-I", path, "--check")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return errors.New(lastLine(msg))
		}
		return fmt.Errorf("helper check failed: %w", err)
	}
	return nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// writeHelper materialises the embedded script in a private temp directory.
func writeHelper() (path string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "pairdesk-viewer-")
	if err != nil {
		return "", nil, fmt.Errorf("screen: temp dir for viewer helper: %w", err)
	}
	path = filepath.Join(dir, "viewer_gtk.py")
	if err := os.WriteFile(path, []byte(viewerScript), 0o500); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("screen: writing viewer helper: %w", err)
	}
	return path, func() { _ = os.RemoveAll(dir) }, nil
}

// HelperEvent is one line of the helper's stdout, decoded.
type HelperEvent struct {
	Kind    string  `json:"kind"` // ready|stream|move|click|scroll|key|quit
	FX      float64 `json:"fx"`   // move: fraction of the video rectangle, 0..1
	FY      float64 `json:"fy"`
	StreamW int32   `json:"stream_w,omitempty"` // stream: decoded video size
	StreamH int32   `json:"stream_h,omitempty"`
	Button  int     `json:"button,omitempty"` // click: 1 left, 2 right, 3 middle
	Press   bool    `json:"press"`            // click, key
	Delta   int     `json:"delta,omitempty"`  // scroll: ticks, positive = up
	Code    int     `json:"code,omitempty"`   // key: Linux KEY_* code
}

// Helper event kinds beyond the InputEvent kinds.
const (
	HelperReady  = "ready"
	HelperStream = "stream"
	HelperQuit   = "quit"
)

// ErrBadHelperLine is returned by ParseHelperLine for lines that are not a
// well-formed helper event.
var ErrBadHelperLine = errors.New("screen: malformed viewer helper line")

// ParseHelperLine decodes one stdout line from the helper. Blank lines are
// rejected with ErrBadHelperLine so callers can skip them cheaply.
func ParseHelperLine(line string) (HelperEvent, error) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '{' {
		return HelperEvent{}, fmt.Errorf("%w: %q", ErrBadHelperLine, line)
	}
	var ev HelperEvent
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		return HelperEvent{}, fmt.Errorf("%w: %v", ErrBadHelperLine, err)
	}
	switch ev.Kind {
	case HelperReady, HelperStream, HelperQuit, KindMove, KindClick, KindScroll, KindKey:
	case "":
		return HelperEvent{}, fmt.Errorf("%w: missing kind", ErrBadHelperLine)
	default:
		return HelperEvent{}, fmt.Errorf("%w: unknown kind %q", ErrBadHelperLine, ev.Kind)
	}
	if ev.Kind == KindMove && (ev.FX < 0 || ev.FX > 1 || ev.FY < 0 || ev.FY > 1 || math.IsNaN(ev.FX) || math.IsNaN(ev.FY)) {
		return HelperEvent{}, fmt.Errorf("%w: move fraction out of range", ErrBadHelperLine)
	}
	if ev.Kind == KindClick && (ev.Button < 1 || ev.Button > 3) {
		return HelperEvent{}, fmt.Errorf("%w: button %d", ErrBadHelperLine, ev.Button)
	}
	if ev.Kind == KindKey && (ev.Code <= 0 || ev.Code > 0x2ff) {
		return HelperEvent{}, fmt.Errorf("%w: key code %d", ErrBadHelperLine, ev.Code)
	}
	return ev, nil
}

// ScaleToHost maps a position given as fractions of the displayed video to
// absolute host pixels for a host screen of w x h. Fractions are clamped to
// 0..1 and the result stays inside [0, w-1] x [0, h-1]. A non-positive size
// yields (0, 0).
func ScaleToHost(fx, fy float64, w, h int32) (x, y int32) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	fx = math.Min(math.Max(fx, 0), 1)
	fy = math.Min(math.Max(fy, 0), 1)
	return int32(math.Round(fx * float64(w-1))), int32(math.Round(fy * float64(h-1)))
}

// ToInputEvent converts a pointer or key helper event into the wire event
// for a host screen of w x h pixels. ok is false for non-input kinds.
func (ev HelperEvent) ToInputEvent(w, h int32) (InputEvent, bool) {
	switch ev.Kind {
	case KindMove:
		x, y := ScaleToHost(ev.FX, ev.FY, w, h)
		return InputEvent{Kind: KindMove, X: x, Y: y}, true
	case KindClick:
		return InputEvent{Kind: KindClick, Button: ev.Button, Press: ev.Press}, true
	case KindScroll:
		return InputEvent{Kind: KindScroll, Delta: ev.Delta}, true
	case KindKey:
		return InputEvent{Kind: KindKey, Code: ev.Code, Press: ev.Press}, true
	}
	return InputEvent{}, false
}
