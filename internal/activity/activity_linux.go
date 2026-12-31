//go:build linux && cgo

package activity

/*
#cgo LDFLAGS: -lX11 -lXss
#include <X11/Xlib.h>
#include <X11/extensions/scrnsaver.h>
*/
import "C"

import (
	"errors"
	"log"
	"os"
	"sync"
	"time"
	"unsafe"

	"github.com/godbus/dbus/v5"

	"blinky/internal/core"
)

type idleSource interface {
	idle(threshold time.Duration) (bool, error)
	name() string
}

type compositeDetector struct {
	src idleSource
}

func New() core.ActivityDetector {
	for _, ctor := range []func() idleSource{
		newLibWayland,
		newGnomeMutter,
		newKdeScreenSaver,
		newLogind,
		newX11ScreenSaver,
		newX11Pointer,
	} {
		if s := ctor(); s != nil {
			log.Printf("activity: using idle source: %s", s.name())
			return &compositeDetector{src: s}
		}
	}
	log.Println("activity: no idle source available, AFK disabled")
	return &compositeDetector{src: &noopSource{}}
}

func (c *compositeDetector) IsUserIdle(t time.Duration) (bool, error) {
	if t <= 0 {
		return false, nil
	}
	return c.src.idle(t)
}

func (c *compositeDetector) IsInCall() (bool, error) { return false, nil }

// GNOME
type gnomeMutter struct{ obj dbus.BusObject }

func newGnomeMutter() idleSource {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil
	}
	obj := conn.Object("org.gnome.Mutter.IdleMonitor", "/org/gnome/Mutter/IdleMonitor/Core")
	var ms uint64
	if err := obj.Call("org.gnome.Mutter.IdleMonitor.GetIdletime", 0).Store(&ms); err != nil {
		return nil
	}
	return &gnomeMutter{obj: obj}
}

func (g *gnomeMutter) idle(t time.Duration) (bool, error) {
	var ms uint64
	if err := g.obj.Call("org.gnome.Mutter.IdleMonitor.GetIdletime", 0).Store(&ms); err != nil {
		return false, err
	}
	return time.Duration(ms)*time.Millisecond >= t, nil
}

func (g *gnomeMutter) name() string { return "gnome-mutter" }

// KDE
type kdeScreenSaver struct{ obj dbus.BusObject }

func newKdeScreenSaver() idleSource {
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil
	}
	obj := conn.Object("org.kde.screensaver", "/ScreenSaver")
	var sec uint32
	if err := obj.Call("org.kde.screensaver.GetSessionIdleTime", 0).Store(&sec); err != nil {
		return nil
	}
	return &kdeScreenSaver{obj: obj}
}

func (k *kdeScreenSaver) idle(t time.Duration) (bool, error) {
	var sec uint32
	if err := k.obj.Call("org.kde.screensaver.GetSessionIdleTime", 0).Store(&sec); err != nil {
		return false, err
	}
	return time.Duration(sec)*time.Second >= t, nil
}

func (k *kdeScreenSaver) name() string { return "kde-screensaver" }

// logind
type logindDetector struct{ obj dbus.BusObject }

func newLogind() idleSource {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil
	}
	for _, path := range []string{
		"/org/freedesktop/login1/session/self",
		"/org/freedesktop/login1/session/auto",
	} {
		obj := conn.Object("org.freedesktop.login1", dbus.ObjectPath(path))
		var idle bool
		if err := obj.Call("org.freedesktop.DBus.Properties.Get", 0,
			"org.freedesktop.login1.Session", "IdleHint").Store(&idle); err == nil {
			return &logindDetector{obj: obj}
		}
	}
	return nil
}

func (l *logindDetector) idle(t time.Duration) (bool, error) {
	var idle bool
	if err := l.obj.Call("org.freedesktop.DBus.Properties.Get", 0,
		"org.freedesktop.login1.Session", "IdleHint").Store(&idle); err != nil {
		return false, err
	}
	if !idle {
		return false, nil
	}
	var since uint64
	if err := l.obj.Call("org.freedesktop.DBus.Properties.Get", 0,
		"org.freedesktop.login1.Session", "IdleSinceHint").Store(&since); err != nil || since == 0 {
		return true, nil
	}
	idleSince := time.Unix(0, int64(since)*1000)
	return time.Since(idleSince) >= t, nil
}

func (l *logindDetector) name() string { return "logind" }

// X11 ScreenSaver
type x11ScreenSaver struct{ display *C.Display }

func newX11ScreenSaver() idleSource {
	d := C.XOpenDisplay(nil)
	if d == nil {
		return nil
	}
	var eb, er C.int
	if C.XScreenSaverQueryExtension(d, &eb, &er) == 0 {
		C.XCloseDisplay(d)
		return nil
	}
	return &x11ScreenSaver{display: d}
}

func (x *x11ScreenSaver) idle(t time.Duration) (bool, error) {
	if x.display == nil {
		return false, errors.New("x11 display closed")
	}
	info := C.XScreenSaverAllocInfo()
	if info == nil {
		return false, errors.New("xss alloc failed")
	}
	defer C.XFree(unsafe.Pointer(info))
	root := C.XDefaultRootWindow(x.display)
	C.XScreenSaverQueryInfo(x.display, root, info)
	idle := time.Duration(uint32(info.idle)) * time.Millisecond
	return idle >= t, nil
}

func (x *x11ScreenSaver) name() string { return "x11-screensaver" }

// X11 pointer
type x11Pointer struct {
	display  *C.Display
	mu       sync.Mutex
	lastX    int
	lastY    int
	lastMove time.Time
}

func newX11Pointer() idleSource {
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		return nil
	}
	d := C.XOpenDisplay(nil)
	if d == nil {
		return nil
	}
	p := &x11Pointer{display: d, lastMove: time.Now()}
	p.lastX, p.lastY = p.pos()
	return p
}

func (x *x11Pointer) pos() (int, int) {
	root := C.XDefaultRootWindow(x.display)
	var rr, cr C.Window
	var rx, ry, wx, wy C.int
	var mask C.uint
	C.XQueryPointer(x.display, root, &rr, &cr, &rx, &ry, &wx, &wy, &mask)
	return int(rx), int(ry)
}

func (x *x11Pointer) idle(t time.Duration) (bool, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	cx, cy := x.pos()
	if cx != x.lastX || cy != x.lastY {
		x.lastX, x.lastY = cx, cy
		x.lastMove = time.Now()
	}
	return time.Since(x.lastMove) >= t, nil
}

func (x *x11Pointer) name() string { return "x11-pointer" }

// noop
type noopSource struct{}

func (n *noopSource) idle(time.Duration) (bool, error) { return false, nil }
func (n *noopSource) name() string                     { return "noop" }
