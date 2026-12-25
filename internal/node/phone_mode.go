package node

import (
	"errors"

	"honshare/internal/ui"
)

// PausePhoneDiscovery hands UDP 5684 to the in-process LAN session. Keep the existing
// HShare PC listener and WinRT bridge alive so the switch is reversible.
func (n *Node) PausePhoneDiscovery() error {
	if !n.p2pMu.TryLock() {
		return errors.New(ui.Text("正在直连，请稍后再切换", "Wait for Wi-Fi Direct to finish before switching."))
	}
	defer n.p2pMu.Unlock()
	if n.phonePaused.Load() {
		return nil
	}
	n.bleMu.Lock()
	b := n.bridge
	n.bleMu.Unlock()
	if b != nil && !b.Exited() {
		if err := b.ScanStop(); err != nil {
			return err
		}
		if err := b.AdvStop(false); err != nil {
			_ = b.ScanStart(true, false)
			return err
		}
	}
	n.phonePaused.Store(true)
	if n.coapDone != nil {
		close(n.coapDone)
		n.coapDone = nil
		n.coapConn.Close()
		n.shareConn.Close()
		n.coapConn, n.shareConn = nil, nil
	}
	return nil
}

func (n *Node) ResumePhoneDiscovery(saved string, conflict bool) error {
	if !n.phonePaused.Swap(false) {
		return nil
	}
	if n.cfg.CoAP {
		if err := n.startCoAP(); err != nil {
			n.emit("error", "", "coap discovery disabled: "+err.Error(), nil)
		}
	}
	if !n.cfg.BLE {
		return nil
	}
	if err := n.RefreshBLE(); err != nil {
		return err
	}
	if saved == "" {
		saved = "winrt-compat"
	}
	return n.SwitchDiscovery(saved, conflict)
}
