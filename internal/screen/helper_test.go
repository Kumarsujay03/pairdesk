package screen

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bendahl/uinput"
)

func TestParseHelperLine(t *testing.T) {
	cases := []struct {
		line string
		want HelperEvent
	}{
		{`{"kind":"ready"}`, HelperEvent{Kind: HelperReady}},
		{`{"kind":"stream","stream_w":1280,"stream_h":720}`, HelperEvent{Kind: HelperStream, StreamW: 1280, StreamH: 720}},
		{`{"kind":"move","fx":0.5,"fy":0.25}`, HelperEvent{Kind: KindMove, FX: 0.5, FY: 0.25}},
		{`  {"kind":"move","fx":0,"fy":1}` + "\n", HelperEvent{Kind: KindMove, FX: 0, FY: 1}},
		{`{"kind":"click","button":2,"press":true}`, HelperEvent{Kind: KindClick, Button: 2, Press: true}},
		{`{"kind":"click","button":1,"press":false}`, HelperEvent{Kind: KindClick, Button: 1}},
		{`{"kind":"scroll","delta":-3}`, HelperEvent{Kind: KindScroll, Delta: -3}},
		{`{"kind":"key","code":30,"press":true}`, HelperEvent{Kind: KindKey, Code: 30, Press: true}},
		{`{"kind":"quit"}`, HelperEvent{Kind: HelperQuit}},
	}
	for _, c := range cases {
		got, err := ParseHelperLine(c.line)
		if err != nil {
			t.Errorf("%s: %v", c.line, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s:\n got %+v\nwant %+v", c.line, got, c.want)
		}
	}
}

func TestParseHelperLineRejects(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"gstreamer: warning",
		`{"kind":"move","fx":1.5,"fy":0}`,
		`{"kind":"move","fx":0,"fy":-0.1}`,
		`{"kind":"click","button":0,"press":true}`,
		`{"kind":"click","button":4,"press":true}`,
		`{"kind":"key","code":0,"press":true}`,
		`{"kind":"key","code":9999,"press":true}`,
		`{"kind":"teleport"}`,
		`{"fx":0.5}`,
		`{"kind":"move","fx":`,
	}
	for _, line := range bad {
		if _, err := ParseHelperLine(line); !errors.Is(err, ErrBadHelperLine) {
			t.Errorf("%q: err = %v, want ErrBadHelperLine", line, err)
		}
	}
}

func TestScaleToHost(t *testing.T) {
	cases := []struct {
		fx, fy float64
		w, h   int32
		x, y   int32
	}{
		{0, 0, 1920, 1080, 0, 0},
		{1, 1, 1920, 1080, 1919, 1079},
		{0.5, 0.5, 1920, 1080, 960, 540}, // 959.5 rounds half away from zero
		{0.25, 0.75, 1280, 800, 320, 599},
		{-2, 3, 1920, 1080, 0, 1079}, // clamped
		{0.5, 0.5, 0, 1080, 0, 0},    // unknown size
		{0.5, 0.5, 1, 1, 0, 0},
	}
	for _, c := range cases {
		x, y := ScaleToHost(c.fx, c.fy, c.w, c.h)
		if x != c.x || y != c.y {
			t.Errorf("ScaleToHost(%v,%v,%d,%d) = %d,%d want %d,%d", c.fx, c.fy, c.w, c.h, x, y, c.x, c.y)
		}
	}
}

func TestHelperEventToInputEvent(t *testing.T) {
	cases := []struct {
		in   HelperEvent
		want InputEvent
		ok   bool
	}{
		{HelperEvent{Kind: KindMove, FX: 1, FY: 0.5}, InputEvent{Kind: KindMove, X: 1919, Y: 540}, true},
		{HelperEvent{Kind: KindClick, Button: 3, Press: true}, InputEvent{Kind: KindClick, Button: 3, Press: true}, true},
		{HelperEvent{Kind: KindScroll, Delta: 2}, InputEvent{Kind: KindScroll, Delta: 2}, true},
		{HelperEvent{Kind: KindKey, Code: uinput.KeyA, Press: false}, InputEvent{Kind: KindKey, Code: uinput.KeyA}, true},
		{HelperEvent{Kind: HelperReady}, InputEvent{}, false},
		{HelperEvent{Kind: HelperQuit}, InputEvent{}, false},
	}
	for _, c := range cases {
		got, ok := c.in.ToInputEvent(1920, 1080)
		if ok != c.ok || got != c.want {
			t.Errorf("%+v -> %+v,%v want %+v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
	// Wire round trip of the one host->viewer event.
	size := InputEvent{Kind: KindSize, X: 2560, Y: 1440}
	back, err := DecodeInput(EncodeInput(size))
	if err != nil || back != size {
		t.Fatalf("size round trip: %+v %v", back, err)
	}
}

// TestEmbeddedScriptCompiles checks the helper is valid Python without
// importing GTK, so it runs on any machine that has python3.
func TestEmbeddedScriptCompiles(t *testing.T) {
	py, err := exec.LookPath(PythonBinary)
	if err != nil {
		t.Skip("python3 not installed")
	}
	if !strings.HasPrefix(viewerScript, "#!/usr/bin/env python3") {
		t.Fatalf("embedded script does not start with a python3 shebang")
	}
	path := filepath.Join(t.TempDir(), "viewer_gtk.py")
	if err := os.WriteFile(path, []byte(viewerScript), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-I", "-m", "py_compile", path).CombinedOutput()
	if err != nil {
		t.Fatalf("py_compile: %v\n%s", err, out)
	}
	// --check must exit 0 or 3 (missing dependency), never crash.
	cmd := exec.Command(py, "-I", path, "--check")
	out, err = cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 3 {
			t.Fatalf("--check: %v\n%s", err, out)
		}
		t.Logf("--check reports missing dependencies (fine on CI): %s", strings.TrimSpace(string(out)))
	}
}

func TestWriteHelper(t *testing.T) {
	path, cleanup, err := writeHelper()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != viewerScript {
		t.Fatalf("written helper differs: %v", err)
	}
	cleanup()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup left %s: %v", path, err)
	}
}
