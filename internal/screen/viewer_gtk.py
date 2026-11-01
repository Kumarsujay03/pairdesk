#!/usr/bin/env python3
"""PairDesk screen viewer helper.

Embedded in the pairdesk binary and written to a temporary file at run time
so the Go side stays cgo-free. Shows a VP8 RTP stream arriving on a loopback
UDP port in a GTK 3 window (GStreamer gtksink) and, in control mode, reports
the operator's real mouse and keyboard as one JSON object per line on stdout:

    {"kind":"ready"}                                  window is up
    {"kind":"stream","stream_w":1280,"stream_h":720}  decoded video size
    {"kind":"move","fx":0.5,"fy":0.25}                fraction of the video
    {"kind":"click","button":1,"press":true}          1 left, 2 right, 3 middle
    {"kind":"scroll","delta":1}                       ticks, positive = up
    {"kind":"key","code":30,"press":true}             Linux KEY_* code
    {"kind":"quit"}                                   window closed / ctrl+alt+q

Pointer positions are reported as fractions (0..1) of the video rectangle
actually displayed inside the widget (gtksink letterboxes to keep the
aspect); the Go side scales them to the host's screen, whose size it learns
from the host over the input channel.

Usage:
    viewer_gtk.py --check
    viewer_gtk.py --port N [--title T] [--control]
"""

import argparse
import json
import signal
import sys

PYGI_PACKAGES = "python3-gi gir1.2-gtk-3.0 gir1.2-gstreamer-1.0 gstreamer1.0-gtk3"


def _die(msg):
    sys.stderr.write(msg + "\n")
    sys.stderr.flush()
    sys.exit(3)


def _import_gi():
    try:
        import gi  # noqa: F401
    except ImportError:
        _die("missing python3-gi (apt install %s)" % PYGI_PACKAGES)
    try:
        gi.require_version("Gtk", "3.0")
        gi.require_version("Gdk", "3.0")
        gi.require_version("Gst", "1.0")
    except ValueError as e:
        _die("missing GObject introspection data: %s (apt install %s)" % (e, PYGI_PACKAGES))
    from gi.repository import Gdk, GLib, Gst, Gtk  # noqa: E402

    return Gdk, GLib, Gst, Gtk


def unix_signal_add(GLib, sig, cb):
    """GLib.unix_signal_add moved to GLibUnix in newer PyGObject."""
    try:
        import gi

        gi.require_version("GLibUnix", "2.0")
        from gi.repository import GLibUnix

        GLibUnix.signal_add(GLib.PRIORITY_DEFAULT, sig, cb)
    except (ImportError, ValueError, AttributeError):
        GLib.unix_signal_add(GLib.PRIORITY_DEFAULT, sig, cb)


def check():
    """Exit 0 when every dependency is present, 3 with a reason otherwise."""
    _, _, Gst, _ = _import_gi()
    Gst.init(None)
    missing = [n for n in ("udpsrc", "rtpjitterbuffer", "rtpvp8depay", "vp8dec", "videoconvert", "gtksink")
               if Gst.ElementFactory.find(n) is None]
    if missing:
        _die("missing GStreamer elements: %s (apt install gstreamer1.0-plugins-good gstreamer1.0-gtk3)" % ", ".join(missing))
    sys.exit(0)


def video_rect(widget_w, widget_h, video_w, video_h):
    """Return (x, y, w, h) of the letterboxed video inside the widget."""
    if widget_w <= 0 or widget_h <= 0 or video_w <= 0 or video_h <= 0:
        return 0, 0, widget_w, widget_h
    scale = min(widget_w / video_w, widget_h / video_h)
    w = video_w * scale
    h = video_h * scale
    return (widget_w - w) / 2.0, (widget_h - h) / 2.0, w, h


class Viewer:
    # GDK button numbers -> PairDesk wire buttons (1 left, 2 right, 3 middle)
    BUTTONS = {1: 1, 3: 2, 2: 3}

    def __init__(self, args, mods):
        self.Gdk, self.GLib, self.Gst, self.Gtk = mods
        Gdk, GLib, Gst, Gtk = mods
        self.control = args.control
        self.video_size = (0, 0)
        self.pressed = set()
        self.scroll_acc = 0.0
        self.last_move = None
        self.quitting = False
        self.out = sys.stdout

        Gst.init(None)
        desc = (
            "udpsrc name=src address=127.0.0.1 port=%d "
            "caps=application/x-rtp,media=video,encoding-name=VP8,payload=96,clock-rate=90000 "
            "! rtpjitterbuffer latency=100 ! rtpvp8depay ! vp8dec ! videoconvert "
            "! gtksink name=sink sync=false" % args.port
        )
        self.pipeline = Gst.parse_launch(desc)
        self.sink = self.pipeline.get_by_name("sink")
        self.sink.get_static_pad("sink").connect("notify::caps", self.on_caps)
        bus = self.pipeline.get_bus()
        bus.add_signal_watch()
        bus.connect("message::error", self.on_gst_error)
        bus.connect("message::eos", lambda *_: self.quit())

        self.win = Gtk.Window(title=args.title)
        self.win.set_default_size(1280, 720)
        self.win.connect("delete-event", lambda *_: (self.quit(), True)[1])
        self.win.connect("key-press-event", self.on_key, True)
        self.win.connect("key-release-event", self.on_key, False)
        self.win.connect("focus-out-event", self.on_focus_out)

        self.widget = self.sink.props.widget
        self.widget.set_can_focus(True)
        self.widget.add_events(
            Gdk.EventMask.POINTER_MOTION_MASK
            | Gdk.EventMask.BUTTON_PRESS_MASK
            | Gdk.EventMask.BUTTON_RELEASE_MASK
            | Gdk.EventMask.SCROLL_MASK
            | Gdk.EventMask.SMOOTH_SCROLL_MASK
        )
        if self.control:
            self.widget.connect("motion-notify-event", self.on_motion)
            self.widget.connect("button-press-event", self.on_button, True)
            self.widget.connect("button-release-event", self.on_button, False)
            self.widget.connect("scroll-event", self.on_scroll)
        self.win.add(self.widget)
        self.win.show_all()
        self.widget.grab_focus()

        for sig in (signal.SIGINT, signal.SIGTERM):
            unix_signal_add(GLib, sig, self.quit)

        if self.pipeline.set_state(Gst.State.PLAYING) == Gst.StateChangeReturn.FAILURE:
            _die("gstreamer pipeline refused to start")
        self.emit({"kind": "ready"})

    # --- output ---------------------------------------------------------

    def emit(self, obj):
        try:
            self.out.write(json.dumps(obj, separators=(",", ":")) + "\n")
            self.out.flush()
        except (BrokenPipeError, OSError):
            # The Go side went away; nothing left to do.
            self.Gtk.main_quit()

    def quit(self, *_):
        if not self.quitting:
            self.quitting = True
            self.release_all()
            self.emit({"kind": "quit"})
            self.pipeline.set_state(self.Gst.State.NULL)
            self.Gtk.main_quit()
        return False

    # --- stream -----------------------------------------------------------

    def on_caps(self, pad, _pspec):
        caps = pad.get_current_caps()
        if caps is None or caps.get_size() == 0:
            return
        st = caps.get_structure(0)
        ok_w, w = st.get_int("width")
        ok_h, h = st.get_int("height")
        if ok_w and ok_h and (w, h) != self.video_size:
            self.video_size = (w, h)
            self.emit({"kind": "stream", "stream_w": w, "stream_h": h})

    def on_gst_error(self, _bus, msg):
        err, dbg = msg.parse_error()
        sys.stderr.write("gstreamer: %s\n%s\n" % (err.message, dbg or ""))
        sys.stderr.flush()
        self.quit()

    # --- pointer ----------------------------------------------------------

    def to_fraction(self, x, y):
        alloc = self.widget.get_allocation()
        vw, vh = self.video_size
        if vw <= 0 or vh <= 0:
            return None
        rx, ry, rw, rh = video_rect(alloc.width, alloc.height, vw, vh)
        if rw <= 0 or rh <= 0:
            return None
        fx = min(max((x - rx) / rw, 0.0), 1.0)
        fy = min(max((y - ry) / rh, 0.0), 1.0)
        return round(fx, 5), round(fy, 5)

    def on_motion(self, _w, ev):
        pos = self.to_fraction(ev.x, ev.y)
        if pos is not None and pos != self.last_move:
            self.last_move = pos
            self.emit({"kind": "move", "fx": pos[0], "fy": pos[1]})
        return True

    def on_button(self, _w, ev, press):
        Gdk = self.Gdk
        if ev.type not in (Gdk.EventType.BUTTON_PRESS, Gdk.EventType.BUTTON_RELEASE):
            return True  # ignore synthetic 2BUTTON/3BUTTON duplicates
        btn = self.BUTTONS.get(ev.button)
        if btn is None:
            return True
        if press:
            self.widget.grab_focus()
            self.on_motion(_w, ev)
        self.emit({"kind": "click", "button": btn, "press": bool(press)})
        return True

    def on_scroll(self, _w, ev):
        Gdk = self.Gdk
        d = ev.direction
        if d == Gdk.ScrollDirection.UP:
            self.emit({"kind": "scroll", "delta": 1})
        elif d == Gdk.ScrollDirection.DOWN:
            self.emit({"kind": "scroll", "delta": -1})
        elif d == Gdk.ScrollDirection.SMOOTH:
            ok, _dx, dy = ev.get_scroll_deltas()
            if ok:
                self.scroll_acc -= dy  # GDK: positive dy scrolls down
                ticks = int(self.scroll_acc)
                if ticks != 0:
                    self.scroll_acc -= ticks
                    self.emit({"kind": "scroll", "delta": ticks})
        return True

    # --- keyboard ---------------------------------------------------------

    def on_key(self, _w, ev, press):
        if not self.control:
            return self.exit_combo(ev)
        if press and self.exit_combo(ev):
            return True
        code = int(ev.hardware_keycode) - 8  # X11/XWayland and Wayland: evdev + 8
        if code <= 0 or code > 0x2ff:
            return True
        if press:
            self.pressed.add(code)
        else:
            self.pressed.discard(code)
        self.emit({"kind": "key", "code": code, "press": bool(press)})
        return True

    def exit_combo(self, ev):
        Gdk = self.Gdk
        mods = ev.state & (Gdk.ModifierType.CONTROL_MASK | Gdk.ModifierType.MOD1_MASK)
        want = Gdk.ModifierType.CONTROL_MASK | Gdk.ModifierType.MOD1_MASK
        if mods == want and ev.keyval in (Gdk.KEY_q, Gdk.KEY_Q):
            self.quit()
            return True
        return False

    def on_focus_out(self, *_):
        self.release_all()
        return False

    def release_all(self):
        for code in sorted(self.pressed):
            self.emit({"kind": "key", "code": code, "press": False})
        self.pressed.clear()


def main(argv):
    ap = argparse.ArgumentParser(description="PairDesk screen viewer helper")
    ap.add_argument("--check", action="store_true", help="verify dependencies and exit")
    ap.add_argument("--port", type=int, help="loopback UDP port carrying VP8 RTP")
    ap.add_argument("--title", default="PairDesk", help="window title")
    ap.add_argument("--control", action="store_true", help="forward mouse and keyboard")
    args = ap.parse_args(argv)
    if args.check:
        check()
    if args.port is None:
        ap.error("--port is required")
    mods = _import_gi()
    Viewer(args, mods)
    mods[3].main()
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
