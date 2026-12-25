package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const alwaysAllowMarker = "always-allow-receive"

// Store only the opt-out so existing and new profiles default to no interruption.
const focusFullscreenMarker = "focus-during-fullscreen"

func alwaysAllowAtStartup(dir string) bool {
	return markerEnabled(dir, alwaysAllowMarker)
}

func markerEnabled(dir, name string) bool {
	info, err := os.Lstat(filepath.Join(dir, name))
	return err == nil && info.Mode().IsRegular()
}

func (d *Desktop) setMarker(name string, enabled bool) error {
	marker := filepath.Join(d.configDir, name)
	if enabled {
		if err := os.MkdirAll(d.configDir, 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			if !errors.Is(err, os.ErrExist) || !markerEnabled(d.configDir, name) {
				return err
			}
		} else if err := f.Close(); err != nil {
			return errors.Join(err, os.Remove(marker))
		}
	} else if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (d *Desktop) SetRespectFullscreen(enabled bool) error {
	d.receiveMu.Lock()
	defer d.receiveMu.Unlock()
	if err := d.setMarker(focusFullscreenMarker, !enabled); err != nil {
		return err
	}
	d.focusDuringFullscreen.Store(!enabled)
	d.mark()
	return nil
}

func (d *Desktop) SetAlwaysAllow(enabled bool) error {
	d.receiveMu.Lock()
	defer d.receiveMu.Unlock()
	if err := d.setMarker(alwaysAllowMarker, enabled); err != nil {
		return err
	}
	d.alwaysAllow.Store(enabled)
	d.mark()
	return nil
}

func (d *Desktop) receiveState() State {
	d.receiveMu.Lock()
	defer d.receiveMu.Unlock()
	s := d.Snapshot()
	if !d.alwaysAllow.Load() || len(s.Requests) == 0 {
		return s
	}
	for _, request := range s.Requests {
		// A failed decision leaves the request available for manual handling.
		_ = d.decide(request.ID, true)
	}
	return d.Snapshot()
}

// Check the live request, not the last debounced UI snapshot. A sender can
// withdraw its offer between the OS delivering the action and this callback.
func (d *Desktop) pendingRequest(id string) bool {
	if strings.HasPrefix(id, "hr:") {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.lan != nil && d.lan.request != nil && d.lan.request.ID == id
	}
	for _, req := range d.n.Pending() {
		if req.ID == id {
			return true
		}
	}
	return false
}
