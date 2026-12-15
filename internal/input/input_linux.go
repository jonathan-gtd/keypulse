//go:build linux

package input

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/jonathan-gtd/keypulse/internal/stats"
)

// Linux input event codes (linux/input-event-codes.h).
const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02

	synReport = 0

	relX            = 0x00
	relY            = 0x01
	relHWheel       = 0x06
	relWheel        = 0x08
	relWheelHiRes   = 0x0b
	relHWheelHiRes  = 0x0c
	keyA            = 30
	keyVolumeUp     = 115
	keyPlayPause    = 164
	btnLeft         = 0x110
	keyMax          = 0x2ff
	relMax          = 0x0f
	inputEventSize  = 24 // struct input_event on 64-bit systems
	rescanEvery     = 3 * time.Second
	heatSampleEvery = 100 * time.Millisecond

	// Two left clicks closer than this count as a double-click, as on Windows.
	doubleClickWindow = 400 * time.Millisecond

	// The pointer counts as captured by a game when the mouse moves but the
	// cursor has not moved for this long.
	capturedAfter = time.Second
)

// evButtons maps Linux mouse buttons to keypulse's.
var evButtons = map[uint16]stats.Button{
	0x110: stats.Left, 0x111: stats.Right, 0x112: stats.Middle,
	0x113: stats.X1, 0x114: stats.X2, // BTN_SIDE, BTN_EXTRA
}

// rawEvent is one input event from a device, with what the device can do.
type rawEvent struct {
	dev       *device
	typ, code uint16
	value     int32
}

type device struct {
	path           string
	f              *os.File
	hiresV, hiresH bool // high-resolution wheel events are sent as well
}

// Run reads keyboards and mice from /dev/input until ctx is done. The events
// are a copy of what the kernel delivers to the compositor: keypulse is not
// in the path between the devices and the applications. The foreground
// application, the cursor position, the clipboard and the screen lock come
// from KDE Plasma (see kwin_linux.go) when it is running.
func Run(ctx context.Context, c *stats.Counter, opt Options) error {
	if opt.CellSize <= 0 {
		opt.CellSize = 40
	}
	layout := strings.ToLower(opt.Layout)
	if layout == "" {
		layout = detectLayout()
	}
	l := &listener{
		c: c, opt: opt, keys: keyTable(layout),
		events: make(chan rawEvent, 1024), gone: make(chan string, 16),
		devices: make(map[string]*device), skipped: make(map[string]bool),
		desk: make(chan deskEvent, 256),
	}
	if err := l.scan(); err != nil {
		return err
	}
	log.Printf("input: %d devices, keyboard layout %s", len(l.devices), layout)
	defer l.closeAll()

	if d, err := startDesktop(opt, l.desk); err != nil {
		log.Printf("desktop: %v — no foreground application, cursor, clipboard or lock counts", err)
	} else {
		defer d.Close()
	}
	return l.loop(ctx)
}

type listener struct {
	c    *stats.Counter
	opt  Options
	keys map[uint16]linuxKey

	events  chan rawEvent
	gone    chan string
	desk    chan deskEvent
	devices map[string]*device
	skipped map[string]bool // event nodes that are neither keyboard nor mouse

	down     [numpadEnter + 1]bool
	downAt   [numpadEnter + 1]time.Time
	btnDown  [stats.NumButtons]time.Time
	lastLeft time.Time

	dx, dy int32
	relAt  time.Time // last mouse movement

	screens []screen
	curPos  point
	haveCur bool
	curAt   time.Time // last cursor movement
	moved   bool      // the cursor moved since the last heatmap sample
	lastPos point
	havePos bool
}

type point struct{ x, y int32 }

func (l *listener) loop(ctx context.Context) error {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	rescan := time.NewTicker(rescanEvery)
	defer rescan.Stop()
	heat := time.NewTicker(heatSampleEvery)
	defer heat.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e := <-l.events:
			l.event(e)
		case d := <-l.desk:
			l.deskEvent(d)
		case p := <-l.gone:
			if d, ok := l.devices[p]; ok {
				d.f.Close()
				delete(l.devices, p)
			}
		case <-rescan.C:
			if err := l.scan(); err != nil {
				log.Printf("input: %v", err)
			}
		case <-heat.C:
			l.sampleCursor()
		case now := <-tick.C:
			l.c.Tick(l.captured(now))
		}
	}
}

// scan opens the keyboards and mice that appeared since the last call.
func (l *listener) scan() error {
	paths, err := filepath.Glob("/dev/input/event*")
	if err != nil {
		return err
	}
	denied := 0
	for _, p := range paths {
		if l.devices[p] != nil || l.skipped[p] {
			continue
		}
		f, err := os.OpenFile(p, os.O_RDONLY|unix.O_CLOEXEC, 0)
		if errors.Is(err, fs.ErrPermission) {
			denied++
			continue
		}
		if err != nil {
			continue
		}
		d, ok := probe(p, f)
		if !ok {
			f.Close()
			l.skipped[p] = true
			continue
		}
		l.devices[p] = d
		go l.read(d)
	}
	// Forget nodes that went away, so a new device reusing the name is probed.
	for p := range l.skipped {
		if _, err := os.Stat(p); err != nil {
			delete(l.skipped, p)
		}
	}
	if denied > 0 && len(l.devices) == 0 {
		return fmt.Errorf("cannot read /dev/input: add the user to the input group (sudo usermod -aG input $USER) and sign in again")
	}
	return nil
}

// probe keeps keyboards (and media key devices) and mice.
func probe(path string, f *os.File) (*device, bool) {
	var keys [keyMax/8 + 1]byte
	var rels [relMax/8 + 1]byte
	ioctlBits(f, evKey, keys[:])
	ioctlBits(f, evRel, rels[:])
	keyboard := bit(keys[:], keyA) || bit(keys[:], keyVolumeUp) || bit(keys[:], keyPlayPause)
	mouse := bit(rels[:], relX) && bit(rels[:], relY) && bit(keys[:], btnLeft)
	if !keyboard && !mouse {
		return nil, false
	}
	return &device{path: path, f: f, hiresV: bit(rels[:], relWheelHiRes), hiresH: bit(rels[:], relHWheelHiRes)}, true
}

// ioctlBits reads the EVIOCGBIT bitmap of one event type.
func ioctlBits(f *os.File, ev int, buf []byte) {
	req := uintptr(2<<30 | len(buf)<<16 | 'E'<<8 | (0x20 + ev)) // _IOC(_IOC_READ, 'E', 0x20+ev, len)
	unix.Syscall(unix.SYS_IOCTL, f.Fd(), req, uintptr(unsafe.Pointer(&buf[0])))
}

func bit(b []byte, n int) bool { return n/8 < len(b) && b[n/8]&(1<<(n%8)) != 0 }

// read forwards the events of one device until it is unplugged or closed.
func (l *listener) read(d *device) {
	var buf [inputEventSize * 64]byte
	for {
		n, err := d.f.Read(buf[:])
		if err != nil {
			l.gone <- d.path
			return
		}
		for i := 0; i+inputEventSize <= n; i += inputEventSize {
			e := buf[i : i+inputEventSize]
			l.events <- rawEvent{
				dev:   d,
				typ:   binary.LittleEndian.Uint16(e[16:]),
				code:  binary.LittleEndian.Uint16(e[18:]),
				value: int32(binary.LittleEndian.Uint32(e[20:])),
			}
		}
	}
}

func (l *listener) closeAll() {
	for _, d := range l.devices {
		d.f.Close()
	}
}

func (l *listener) event(e rawEvent) {
	switch e.typ {
	case evKey:
		if b, ok := evButtons[e.code]; ok {
			l.button(b, e.value)
		} else {
			l.key(e.code, e.value)
		}
	case evRel:
		switch e.code {
		case relX:
			l.dx += e.value
		case relY:
			l.dy += e.value
		case relWheelHiRes: // 120 per notch, like Windows
			l.c.Wheel(int(e.value), false)
		case relHWheelHiRes:
			l.c.Wheel(int(e.value), true)
		case relWheel:
			if !e.dev.hiresV {
				l.c.Wheel(int(e.value)*120, false)
			}
		case relHWheel:
			if !e.dev.hiresH {
				l.c.Wheel(int(e.value)*120, true)
			}
		}
	case evSyn:
		if e.code == synReport && (l.dx != 0 || l.dy != 0) {
			l.c.Move(math.Hypot(float64(l.dx), float64(l.dy)))
			l.dx, l.dy = 0, 0
			l.relAt = time.Now()
			l.moved = true
		}
	}
}

func (l *listener) key(code uint16, value int32) {
	k, ok := l.keys[code]
	if !ok || k.vk < 0 || k.vk >= len(l.down) {
		return
	}
	id := k.vk
	now := time.Now()
	switch value {
	case 0: // release
		if l.down[id] {
			l.c.KeyHold(float64(now.Sub(l.downAt[id]).Microseconds()) / 1000)
		}
		l.down[id] = false
	case 1: // press; 2 is the auto-repeat of a held key
		if l.down[id] {
			return
		}
		l.down[id], l.downAt[id] = true, now
		l.c.Key(keyNames[id], category(id), handFor(k.scan, k.e0))
		if combo := shortcutName(id, func(k int) bool { return l.down[k] }); combo != "" {
			l.c.Shortcut(combo)
		}
	}
}

func (l *listener) button(b stats.Button, value int32) {
	now := time.Now()
	switch value {
	case 1:
		l.c.Click(b)
		l.btnDown[b] = now
		if b == stats.Left {
			if !l.lastLeft.IsZero() && now.Sub(l.lastLeft) <= doubleClickWindow {
				l.c.DoubleClick()
				l.lastLeft = time.Time{} // a triple click is not two doubles
			} else {
				l.lastLeft = now
			}
		}
		if l.opt.Heatmap && l.haveCur && !l.captured(now) {
			x, y := l.cell(l.curPos)
			l.c.Heat(stats.Cell{Kind: stats.Click, X: x, Y: y})
		}
	case 0:
		if t := l.btnDown[b]; !t.IsZero() {
			l.c.ClickHold(float64(now.Sub(t).Microseconds()) / 1000)
			l.btnDown[b] = time.Time{}
		}
	}
}

// captured reports whether a game holds the pointer: the mouse moves, the
// cursor does not.
func (l *listener) captured(now time.Time) bool {
	return l.haveCur && now.Sub(l.relAt) < capturedAfter && now.Sub(l.curAt) > capturedAfter
}

func (l *listener) deskEvent(d deskEvent) {
	switch d.kind {
	case deskActive:
		l.c.SetApp(appName(d.pid, d.class))
	case deskScreens:
		l.screens = d.screens
	case deskClipboard:
		l.c.Clipboard()
	case deskLock:
		l.c.Lock()
	case deskUnlock:
		l.c.Unlock()
	case deskCursor:
		l.cursor(d.pos)
	}
}

// cursor adds the on-screen distance covered by the cursor since the
// previous position, converted to meters with the physical size of the screen.
func (l *listener) cursor(p point) {
	now := time.Now()
	if l.haveCur && p != l.curPos {
		d := math.Hypot(float64(p.x-l.curPos.x), float64(p.y-l.curPos.y))
		meters := d * l.metersPerPixel(p)
		l.c.Cursor(meters)
		// Over more than a second the mouse simply stood still in between.
		if since := now.Sub(l.curAt); since > 0 && since <= time.Second {
			l.c.CursorSpeed(meters / since.Seconds())
		}
	}
	if !l.haveCur || p != l.curPos {
		l.curAt = now
	}
	l.curPos, l.haveCur = p, true
}

// sampleCursor adds the cursor position to the heatmap, at most every
// heatSampleEvery and only after the mouse moved.
func (l *listener) sampleCursor() {
	if !l.opt.Heatmap || !l.moved || !l.haveCur {
		return
	}
	l.moved = false
	if (l.havePos && l.curPos == l.lastPos) || l.captured(time.Now()) {
		return
	}
	l.lastPos, l.havePos = l.curPos, true
	x, y := l.cell(l.curPos)
	l.c.Heat(stats.Cell{Kind: stats.Move, X: x, Y: y})
}

// cell converts screen coordinates to heatmap cells, counted from the
// top-left corner of the desktop.
func (l *listener) cell(p point) (int32, int32) {
	var left, top int32
	for i, s := range l.screens {
		if i == 0 || s.x < left {
			left = s.x
		}
		if i == 0 || s.y < top {
			top = s.y
		}
	}
	cs := int32(l.opt.CellSize)
	return (p.x - left) / cs, (p.y - top) / cs
}

func (l *listener) metersPerPixel(p point) float64 {
	for _, s := range l.screens {
		if p.x >= s.x && p.x < s.x+s.w && p.y >= s.y && p.y < s.y+s.h {
			return s.mpp
		}
	}
	return 0.0254 / 96
}

// appName is the process name of the foreground window, in lower case,
// or its window class when the process cannot be read.
func appName(pid int, class string) string {
	if pid > 0 {
		if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm"); err == nil {
			if n := strings.TrimSpace(string(b)); n != "" {
				return strings.ToLower(n)
			}
		}
	}
	if class != "" {
		return strings.ToLower(class)
	}
	return stats.UnknownApp
}
