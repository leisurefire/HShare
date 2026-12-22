package winrt

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestGattStreamReadDeadline(t *testing.T) {
	gs := newGattStream(nil, true, "dev1", "2A01", "", 517)
	_ = gs.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
	var buf [16]byte
	start := time.Now()
	_, err := gs.Read(buf[:])
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected os.ErrDeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed < 25*time.Millisecond || elapsed > 500*time.Millisecond {
		t.Fatalf("unexpected deadline duration: %v", elapsed)
	}
	// Clear deadline and verify normal delivery works afterwards.
	_ = gs.SetReadDeadline(time.Time{})
	gs.push([]byte("ok"))
	n, err := gs.Read(buf[:])
	if err != nil || string(buf[:n]) != "ok" {
		t.Fatalf("post-deadline read: n=%d data=%q err=%v", n, string(buf[:n]), err)
	}
}

func TestBridgeInfoLive(t *testing.T) {
	bin, err := LocateBinary("")
	if err != nil {
		t.Skipf("honshare-winrt.exe not built yet: %v", err)
	}
	b, err := Start(bin)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer b.Close()

	info, err := b.Info()
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Hostname == "" {
		t.Fatalf("expected non-empty hostname: %+v", info)
	}
	t.Logf("WinRT Info: bt_mac=%s ext_adv=%v peripheral=%v ch=%d freq=%d p2p_mac=%s host=%s",
		info.BtMac, info.ExtAdvSupported, info.PeripheralSupported,
		info.WifiChannel, info.WifiFreq, info.P2pMac, info.Hostname)
}
