package node

import (
	"crypto/sha256"
	"errors"

	"honshare/internal/proto"
	"honshare/internal/winrt"
)

// Session only. Record the key from a completed incoming direct transfer,
// never a public broadcast identifier, nickname or LAN identity.
func (n *Node) rememberSender(der []byte) {
	if len(der) == 0 {
		return
	}
	n.historyMu.Lock()
	defer n.historyMu.Unlock()
	if n.senders == nil {
		n.senders = make(map[[32]byte]struct{})
	}
	n.senders[sha256.Sum256(der)] = struct{}{}
}
func (n *Node) ClearSenders() error {
	if !n.p2pMu.TryLock() {
		return errors.New("直连进行中，请稍后重试")
	}
	defer n.p2pMu.Unlock()
	if n.limited.Load() {
		return errors.New("请先切换到不可发现")
	}
	n.historyMu.Lock()
	n.senders = nil
	n.historyMu.Unlock()
	return nil
}

func (n *Node) KnownSenders() int {
	n.historyMu.Lock()
	defer n.historyMu.Unlock()
	return len(n.senders)
}
func (n *Node) Limited() bool { return n.limited.Load() }
func (n *Node) permitSender(der []byte) bool {
	if !n.invisible.Load() {
		return true
	}
	if !n.limited.Load() || len(der) == 0 {
		return false
	}
	n.historyMu.Lock()
	defer n.historyMu.Unlock()
	_, ok := n.senders[sha256.Sum256(der)]
	return ok
}

// Only emit the existing correlation slots. This cannot guarantee what a
// phone shows. Frames remain observable to nearby Bluetooth scanners.
func restrictIntel(req *winrt.AdvStartReq) error {
	if req.Backend != "intel-ioctl" || len(req.Slots) != 3 {
		return errors.New("缺少 Intel 增强关联广播")
	}
	a, b := req.Slots[1], req.Slots[2]
	if len(a.MfgData) != 22 || a.MfgData[0] != proto.BLEAdvTypeSecureMfg || len(a.SvcData) != 13 || a.SvcData[0] != proto.BLEAdvTypeSecureSvc || len(b.MfgData) != 22 || b.MfgData[0] != proto.BLEAdvTypeSecureMfg1E || len(b.SvcData) != 0 {
		return errors.New("关联广播格式不符合预期")
	}
	*req = winrt.AdvStartReq{Backend: "intel-ioctl", Slots: []winrt.AdvSlot{{MfgCompany: a.MfgCompany, MfgData: a.MfgData, SvcUUID: a.SvcUUID, SvcData: a.SvcData}, {MfgCompany: b.MfgCompany, MfgData: b.MfgData}}, IntervalUnits: req.IntervalUnits, GattServer: true, MfgCompany: req.MfgCompany, SvcUUID: req.SvcUUID}
	return nil
}

// Enter this mode from hidden, so any error leaves public discovery off.
func (n *Node) StartLimited() error {
	if !n.p2pMu.TryLock() {
		return errors.New("请等待直连完成")
	}
	defer n.p2pMu.Unlock()
	if !n.invisible.Load() || n.phonePaused.Load() || n.KnownSenders() == 0 {
		return errors.New("请先在公开模式通过蓝牙直连接收一次文件")
	}
	n.bleMu.Lock()
	b, radio := n.bridge, n.radio
	n.bleMu.Unlock()
	if b == nil || !intelPlugin.available(radio) {
		return errors.New("Intel 增强不可用，已保持隐藏")
	}
	res, err := n.SetBLEConfig("intel-ioctl", "known-intel", "dual")
	if err == nil {
		err = validateBroadcast("intel-ioctl", res)
	}
	if err == nil {
		slots, _ := res["intel_slots"].([]any)
		if len(slots) != 2 {
			err = errors.New("关联广播通道不完整")
		}
	}
	if err != nil {
		stopErr := b.AdvStop(false)
		n.stopUnconfirmed.Store(stopErr != nil)
		return errors.Join(err, stopErr)
	}
	n.limited.Store(true)
	return nil
}
