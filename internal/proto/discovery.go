package proto

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Discovery protocol (LAN broadcast + real BLE / CoAP discovery).
const (
	UDPMagic       = "HONORSHARE/1"
	DefaultUDPPort = 16777 // discovery beacon port
	DefaultTCPPort = 16778 // control channel port
	ProtoVersion   = 2
	ShareProto     = "honorshare"
)

// Device type codes used across BLE, CoAP, and LAN discovery.
const (
	DevicePhone         = 0
	DevicePC            = 3
	DeviceTV            = 4
	DevicePad           = 5
	DeviceLandscapeFold = 6
	DeviceVerticalFold  = 7
)

// DeviceInfo describes a discovered peer across BLE, CoAP, and LAN beacons.
type DeviceInfo struct {
	Magic        string `json:"magic"`
	Summary      string `json:"summary"`  // 32-hex (LAN) or 12-hex (BLE) device hash
	Nickname     string `json:"nickname"` // user-visible name
	BtName       string `json:"btname"`   // bluetooth-style name
	DeviceType   int    `json:"deviceType"`
	Port         int    `json:"port"`              // TCP port for the control channel
	UDPPort      int    `json:"udpPort,omitempty"` // UDP port the peer listens on for beacons
	ShareProto   string `json:"shareProto"`
	ProtoVersion int    `json:"protoVersion"`
	OS           string `json:"os,omitempty"`
	UDID         string `json:"udid,omitempty"`       // device UDID from CoAP discovery
	Capability   uint32 `json:"capability,omitempty"` // capabilityBitmap[0]
	// DTCPPort / DFilePort are the real HONOR protocol ports advertised by
	// honshare peers (in the LAN beacon and in the CoAP serviceData string).
	DTCPPort  int `json:"dtcpPort,omitempty"`
	DFilePort int `json:"dfilePort,omitempty"`

	// Real-device BLE discovery metadata (0x027D / 0x09C6 / 0xFE35).
	BLEAddr     string `json:"bleAddr,omitempty"`
	BLEAddrType string `json:"bleAddrType,omitempty"`
	BLESummary  string `json:"bleSummary,omitempty"` // 12 uppercase hex chars
	BLEPublish  bool   `json:"blePublish,omitempty"` // true when peer advertises Share Publish=010001
	DeviceHash  string `json:"deviceHash,omitempty"` // 40-hex RSA pubkey hash (BLE 0x1F & CoAP extendServiceData summary:)
	IsHuawei    bool   `json:"isHuawei,omitempty"`
	NearbyVer   int    `json:"nearbyVer,omitempty"`
	RSSI        int    `json:"rssi,omitempty"`
	Transport   string `json:"transport,omitempty"` // "ble", "lan", "coap", "ble+lan"

	IP       string    `json:"ip,omitempty"` // filled in by receiver
	BLESeen  time.Time `json:"-"`
	LastSeen time.Time `json:"-"`
}

// TableKey is the device-table key: UDID when present, else 12-hex BLESummary, else Summary.
func (d DeviceInfo) TableKey() string {
	if d.UDID != "" {
		return "udid:" + d.UDID
	}
	if d.BLESummary != "" {
		return "ble:" + strings.ToUpper(d.BLESummary)
	}
	return "sum:" + d.Summary
}

// SummaryFromID builds a 16-byte device summary hash from a seed string.
func SummaryFromID(seed string) string {
	h := sha256.Sum256([]byte("honshare-summary:" + seed))
	return hex.EncodeToString(h[:16])
}

// RandomSummary returns a random persistent-looking summary.
func RandomSummary() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// EncodeBeacon serialises a discovery beacon.
func EncodeBeacon(d DeviceInfo) []byte {
	d.Magic = UDPMagic
	d.ShareProto = ShareProto
	d.ProtoVersion = ProtoVersion
	d.IP = "" // receiver fills IP from UDP source
	b, _ := json.Marshal(d)
	return b
}

// DecodeBeacon parses a beacon, validating the magic.
func DecodeBeacon(b []byte) (DeviceInfo, error) {
	var d DeviceInfo
	if err := json.Unmarshal(b, &d); err != nil {
		return d, err
	}
	if d.Magic != UDPMagic {
		return d, fmt.Errorf("not a honshare beacon")
	}
	if d.ProtoVersion != ProtoVersion {
		return d, fmt.Errorf("unsupported proto version %d", d.ProtoVersion)
	}
	if d.ShareProto != ShareProto {
		return d, fmt.Errorf("unsupported share proto %q", d.ShareProto)
	}
	if d.Summary == "" || d.Port == 0 {
		return d, fmt.Errorf("incomplete beacon")
	}
	return d, nil
}

// DeviceTable is a thread-safe set of discovered peers.
type DeviceTable struct {
	mu      sync.Mutex
	devices map[string]DeviceInfo
	TTL     time.Duration
}

func NewDeviceTable(ttl time.Duration) *DeviceTable {
	if ttl <= 0 {
		ttl = 20 * time.Second
	}
	return &DeviceTable{devices: map[string]DeviceInfo{}, TTL: ttl}
}

func mergeDeviceFields(dst *DeviceInfo, old DeviceInfo) {
	if dst.UDPPort == 0 {
		dst.UDPPort = old.UDPPort
	}
	if dst.DTCPPort == 0 {
		dst.DTCPPort = old.DTCPPort
	}
	if dst.DFilePort == 0 {
		dst.DFilePort = old.DFilePort
	}
	if dst.UDID == "" {
		dst.UDID = old.UDID
	}
	if dst.IP == "" {
		dst.IP = old.IP
	}
	if dst.Port == 0 {
		dst.Port = old.Port
	}
	dstHexOnly := dst.Nickname == "" || (dst.BLESummary != "" && strings.EqualFold(dst.Nickname, dst.BLESummary))
	oldHasRealName := old.Nickname != "" && (old.BLESummary == "" || !strings.EqualFold(old.Nickname, old.BLESummary))
	dstTruncated := strings.HasSuffix(dst.Nickname, "...")
	oldTruncated := strings.HasSuffix(old.Nickname, "...")
	if (dstHexOnly && oldHasRealName) || (dstTruncated && oldHasRealName && !oldTruncated) {
		dst.Nickname = old.Nickname
	}
	dstBtHexOnly := dst.BtName == "" || (dst.BLESummary != "" && strings.EqualFold(dst.BtName, dst.BLESummary))
	oldHasRealBt := old.BtName != "" && (old.BLESummary == "" || !strings.EqualFold(old.BtName, old.BLESummary))
	if (dstBtHexOnly && oldHasRealBt) || (strings.HasSuffix(dst.BtName, "...") && oldHasRealBt && !strings.HasSuffix(old.BtName, "...")) {
		dst.BtName = old.BtName
	}
	// Prefer a Publish=010001 (receivable) BLE address over a Subscribe-only (Publish=000000) address.
	if dst.BLEAddr == "" || (!dst.BLEPublish && old.BLEPublish && old.BLEAddr != "") {
		dst.BLESeen = old.BLESeen
		dst.BLEAddr = old.BLEAddr
		dst.BLEAddrType = old.BLEAddrType
		if old.BLEPublish {
			dst.BLEPublish = true
		}
	}
	if dst.BLESummary == "" {
		dst.BLESummary = old.BLESummary
	}
	if dst.DeviceHash == "" {
		dst.DeviceHash = old.DeviceHash
	}
	if !dst.IsHuawei && old.IsHuawei {
		dst.IsHuawei = true
	}
	if dst.NearbyVer == 0 {
		dst.NearbyVer = old.NearbyVer
	}
	if dst.RSSI == 0 {
		dst.RSSI = old.RSSI
	}
	if dst.BLEAddr != "" && dst.IP != "" {
		dst.Transport = "ble+lan"
	} else if dst.BLEAddr != "" && dst.Transport == "" {
		dst.Transport = "ble"
	} else if dst.Transport == "" {
		dst.Transport = old.Transport
	}
}

// Upsert records a device; it returns true if the device is newly discovered
// (or just gained a human-readable nickname when previously hex-only).
func (t *DeviceTable) Upsert(d DeviceInfo) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	d.LastSeen = time.Now()
	if d.BLEAddr != "" {
		d.BLESeen = d.LastSeen
	}
	if d.BLESummary != "" {
		d.BLESummary = strings.ToUpper(d.BLESummary)
	}
	key := d.TableKey()
	existed := false
	gainedName := false

	if old, ok := t.devices[key]; ok {
		if old.expireBLE(t.TTL) {
			gainedName = true
		}
		existed = true
		if old.Nickname == old.BLESummary && d.Nickname != "" && d.Nickname != d.BLESummary || d.BLEPublish && (!old.BLEPublish || d.BLEAddr != old.BLEAddr) {
			gainedName = true
		}
		mergeDeviceFields(&d, old)
	}

	// Cross-layer merge: match existing entries by same UDID, same IP+name,
	// or same Nickname when merging BLE <-> CoAP/LAN records for one phone.
	for k, old := range t.devices {
		if k == key {
			continue
		}
		if d.UDID != "" && old.UDID != "" && !strings.EqualFold(d.UDID, old.UDID) {
			continue
		}
		sameIPName := d.IP != "" && old.IP == d.IP && d.Nickname != "" && (old.Nickname == d.Nickname || old.BtName == d.Nickname)
		sameBLEName := d.Nickname != "" && d.Nickname != d.BLESummary &&
			old.Nickname != "" && nameMatchesOrTrunc(old.Nickname, d.Nickname) &&
			((d.BLEAddr != "" && old.BLEAddr == "") || (d.BLEAddr == "" && old.BLEAddr != ""))
		sameBLESum := d.BLESummary != "" && old.BLESummary != "" && strings.EqualFold(d.BLESummary, old.BLESummary)
		sameBLEAddr := d.BLEAddr != "" && old.BLEAddr != "" && strings.EqualFold(d.BLEAddr, old.BLEAddr)
		sameDevHash := d.DeviceHash != "" && old.DeviceHash != "" && strings.EqualFold(d.DeviceHash, old.DeviceHash)
		if d.BLESummary != "" && old.BLESummary != "" && !sameBLESum && !sameDevHash {
			if sameBLEAddr {
				if old.IP == "" {
					delete(t.devices, k)
				} else {
					old.BLEAddr = ""
					old.BLEAddrType = ""
					old.BLEPublish = false
					old.Transport = "lan"
					t.devices[k] = old
				}
			}
			continue
		}
		if sameIPName || sameBLEName || sameBLESum || sameBLEAddr || sameDevHash {
			if old.expireBLE(t.TTL) {
				gainedName = true
			}
			if old.BLEAddr == "" && d.BLEAddr != "" || old.UDID == "" && d.UDID != "" {
				gainedName = true
			}
			mergeDeviceFields(&d, old)
			// Prefer UDID key if either record has one.
			if d.UDID != "" {
				key = d.TableKey()
			}
			delete(t.devices, k)
			existed = true
		}
	}

	t.devices[key] = d
	return !existed || gainedName
}

// nameMatchesOrTrunc matches exact names or BLE 24-byte "..." truncated nicknames
// (e.g. "ExampleUser的Mate 60..." vs "ExampleUser的Mate 60 Pro").
func nameMatchesOrTrunc(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	if strings.HasSuffix(a, "...") && len(a) > 6 {
		pref := strings.TrimSuffix(a, "...")
		if strings.HasPrefix(strings.ToLower(b), strings.ToLower(pref)) {
			return true
		}
	}
	if strings.HasSuffix(b, "...") && len(b) > 6 {
		pref := strings.TrimSuffix(b, "...")
		if strings.HasPrefix(strings.ToLower(a), strings.ToLower(pref)) {
			return true
		}
	}
	return false
}

// Get looks a device up by its table key or by any of its identity strings
// (UDID, summary, BLE summary, BLE address).
func (t *DeviceTable) Get(id string) (DeviceInfo, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, d := range t.devices {
		if time.Since(d.LastSeen) > t.TTL {
			delete(t.devices, key)
		} else if d.expireBLE(t.TTL) {
			t.devices[key] = d
		}
	}
	if d, ok := t.devices[id]; ok {
		return d, true
	}
	if d, ok := t.devices["udid:"+id]; ok {
		return d, true
	}
	if d, ok := t.devices["ble:"+strings.ToUpper(id)]; ok {
		return d, true
	}
	if d, ok := t.devices["sum:"+id]; ok {
		return d, true
	}
	for _, d := range t.devices {
		if strings.EqualFold(d.Summary, id) || strings.EqualFold(d.UDID, id) ||
			(d.BLESummary != "" && strings.EqualFold(d.BLESummary, id)) ||
			(d.BLEAddr != "" && strings.EqualFold(d.BLEAddr, id)) {
			return d, true
		}
	}
	return DeviceInfo{}, false
}

// List returns live devices (expired entries are dropped).
func (t *DeviceTable) List() []DeviceInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	out := make([]DeviceInfo, 0, len(t.devices))
	for k, d := range t.devices {
		if now.Sub(d.LastSeen) > t.TTL {
			delete(t.devices, k)
			continue
		}
		if d.expireBLE(t.TTL) {
			t.devices[k] = d
		}
		out = append(out, d)
	}
	return out
}

// Continuing LAN traffic must not keep a stale Bluetooth address alive.
func (d *DeviceInfo) expireBLE(ttl time.Duration) bool {
	if d.BLEAddr == "" || time.Since(d.BLESeen) <= ttl {
		return false
	}
	d.BLEAddr = ""
	d.BLEAddrType = ""
	d.BLEPublish = false
	d.Transport = "lan"
	return true
}

// Sweep removes expired devices and returns those removed.
func (t *DeviceTable) Sweep() []DeviceInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	var lost []DeviceInfo
	for k, d := range t.devices {
		if now.Sub(d.LastSeen) > t.TTL {
			delete(t.devices, k)
			lost = append(lost, d)
		}
	}
	return lost
}
