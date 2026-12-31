//go:build linux && cgo

package activity

import (
	"log"
	"time"

	wlidle "github.com/VadimTotok/wayland-idle-go"

	"blinky/internal/config"
)

type libWayland struct {
	w *wlidle.Watcher
}

func newLibWayland() idleSource {
	cfg := config.LoadOrDefault()
	timeout := cfg.Timer.AFKThreshold
	if timeout <= 0 {
		return nil
	}
	w, err := wlidle.New(timeout)
	if err != nil {
		log.Printf("activity: wayland watcher: %v", err)
		return nil
	}
	return &libWayland{w: w}
}

func (l *libWayland) idle(time.Duration) (bool, error) {
	return l.w.Idle(), nil
}

func (l *libWayland) name() string {
	return "wayland-ext-idle-lib"
}
