//go:build linux

package input

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/godbus/dbus/v5"
)

// KDE Plasma gives keypulse what the kernel does not: the foreground window,
// the cursor position and the screen layout come from a small KWin script
// that calls keypulse over the session bus; the lock state from the
// org.freedesktop.ScreenSaver signal; clipboard changes from Klipper's
// signal, without reading the content.

const (
	busName    = "org.keypulse.KeyPulse"
	busPath    = "/org/keypulse/KeyPulse"
	busIface   = "org.keypulse.KeyPulse"
	scriptName = "keypulse"
)

// kwinScript reports to keypulse. Cursor positions are sent at most every
// 25 ms, enough for the length of the cursor path.
const kwinScript = `
const S = "` + busName + `", P = "` + busPath + `", I = "` + busIface + `";
const PER_APP = %t, CURSOR = %t;
function active(w) {
    if (w) callDBus(S, P, I, "Active", String(w.pid || 0), String(w.resourceClass || ""));
}
function screens() {
    callDBus(S, P, I, "Screens", workspace.screens.map(function (s) {
        return [s.name, s.geometry.x, s.geometry.y, s.geometry.width, s.geometry.height].join(",");
    }).join(";"));
}
if (PER_APP) {
    workspace.windowActivated.connect(active);
    active(workspace.activeWindow);
}
if (CURSOR) {
    workspace.screensChanged.connect(screens);
    screens();
    var last = 0;
    workspace.cursorPosChanged.connect(function () {
        var t = Date.now();
        if (t - last < 25) return;
        last = t;
        var p = workspace.cursorPos;
        callDBus(S, P, I, "Cursor", p.x + "," + p.y);
    });
}
`

type deskKind int

const (
	deskActive deskKind = iota
	deskCursor
	deskScreens
	deskClipboard
	deskLock
	deskUnlock
)

type deskEvent struct {
	kind    deskKind
	pid     int
	class   string
	pos     point
	screens []screen
}

// screen is a monitor in desktop coordinates, with its pixel pitch.
type screen struct {
	name       string
	x, y, w, h int32
	mpp        float64 // meters per pixel
}

type desktop struct {
	conn   *dbus.Conn
	script bool
}

// bridge receives the KWin script's calls.
type bridge struct{ out chan<- deskEvent }

func (b bridge) Active(pid, class string) *dbus.Error {
	n, _ := strconv.Atoi(pid)
	b.send(deskEvent{kind: deskActive, pid: n, class: class})
	return nil
}

func (b bridge) Cursor(xy string) *dbus.Error {
	xs, ys, ok := strings.Cut(xy, ",")
	x, err1 := strconv.ParseFloat(xs, 64)
	y, err2 := strconv.ParseFloat(ys, 64)
	if ok && err1 == nil && err2 == nil {
		b.send(deskEvent{kind: deskCursor, pos: point{int32(x), int32(y)}})
	}
	return nil
}

func (b bridge) Screens(list string) *dbus.Error {
	var ss []screen
	for _, item := range strings.Split(list, ";") {
		f := strings.Split(item, ",")
		if len(f) != 5 {
			continue
		}
		var n [4]int32
		for i := range n {
			v, _ := strconv.ParseFloat(f[i+1], 64)
			n[i] = int32(v)
		}
		s := screen{name: f[0], x: n[0], y: n[1], w: n[2], h: n[3], mpp: 0.0254 / 96}
		if mm := edidWidthMM(s.name); mm > 0 && s.w > 0 {
			s.mpp = float64(mm) / 1000 / float64(s.w)
		}
		ss = append(ss, s)
	}
	b.send(deskEvent{kind: deskScreens, screens: ss})
	return nil
}

// send never blocks a D-Bus call: when keypulse is busy, a sample is dropped.
func (b bridge) send(e deskEvent) {
	select {
	case b.out <- e:
	default:
	}
}

func startDesktop(opt Options, out chan<- deskEvent) (*desktop, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, err
	}
	d := &desktop{conn: conn}
	b := bridge{out: out}

	if opt.Session || opt.Clipboard {
		if opt.Session {
			conn.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.ScreenSaver"), dbus.WithMatchMember("ActiveChanged"))
		}
		if opt.Clipboard {
			conn.AddMatchSignal(dbus.WithMatchMember("clipboardHistoryUpdated"))
		}
		sig := make(chan *dbus.Signal, 16)
		conn.Signal(sig)
		go func() {
			for s := range sig {
				switch {
				case strings.HasSuffix(s.Name, ".ActiveChanged") && len(s.Body) == 1:
					if on, ok := s.Body[0].(bool); ok && on {
						b.send(deskEvent{kind: deskLock})
					} else if ok {
						b.send(deskEvent{kind: deskUnlock})
					}
				case strings.HasSuffix(s.Name, ".clipboardHistoryUpdated"):
					b.send(deskEvent{kind: deskClipboard})
				}
			}
		}()
	}

	// The cursor position is always needed: cursor_m is always reported.
	{
		reply, err := conn.RequestName(busName, dbus.NameFlagDoNotQueue)
		if err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
			d.Close()
			return nil, fmt.Errorf("cannot own %s on the session bus: %v", busName, err)
		}
		if err := conn.Export(b, busPath, busIface); err != nil {
			d.Close()
			return nil, err
		}
		if err := d.loadScript(fmt.Sprintf(kwinScript, opt.PerApp, true)); err != nil {
			d.Close()
			return nil, fmt.Errorf("KWin script: %w", err)
		}
	}
	return d, nil
}

func (d *desktop) loadScript(src string) error {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	path := filepath.Join(dir, "keypulse-kwin.js")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		return err
	}
	kwin := d.conn.Object("org.kde.KWin", "/Scripting")
	kwin.Call("org.kde.kwin.Scripting.unloadScript", 0, scriptName) // left over by a previous run
	var id int32
	if err := kwin.Call("org.kde.kwin.Scripting.loadScript", 0, path, scriptName).Store(&id); err != nil {
		return err
	}
	if id < 0 {
		return fmt.Errorf("KWin refused %s", path)
	}
	d.script = true
	return kwin.Call("org.kde.kwin.Scripting.start", 0).Err
}

func (d *desktop) Close() {
	if d.script {
		d.conn.Object("org.kde.KWin", "/Scripting").Call("org.kde.kwin.Scripting.unloadScript", 0, scriptName)
	}
	d.conn.Close()
}

// edidWidthMM returns the width of the picture of a connected output, in
// millimeters, from its EDID (0 when unknown). name is the KWin output
// name, e.g. DP-1, which the DRM connector carries as card1-DP-1.
func edidWidthMM(name string) int {
	matches, _ := filepath.Glob("/sys/class/drm/card*-" + name + "/edid")
	for _, m := range matches {
		e, err := os.ReadFile(m)
		if err != nil || len(e) < 128 {
			continue
		}
		// First detailed timing descriptor: image size in millimeters.
		if mm := int(e[66]) | int(e[68]&0xF0)<<4; mm > 0 {
			return mm
		}
		if cm := int(e[21]); cm > 0 { // basic display parameters, in centimeters
			return cm * 10
		}
	}
	return 0
}
