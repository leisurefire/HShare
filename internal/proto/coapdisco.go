package proto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
)

// HONOR Share discovery over CoAP (captured from HNOfficeCenter <-> Mate 60 Pro).
//
// Two plaintext CoAP endpoints were observed on the local WLAN:
//
//	UDP 5684  NON POST  Uri-Path "device_discover"   JSON payload, ~1 s period
//	          PC -> 255.255.255.255:5684 with 541-byte JSON
//	          phone -> PC:5684 (and broadcast) with 348/403-byte JSON
//	          phone answers the PC's own port-52478 broadcast with 4.04 Not Found
//	UDP 5700  NON GET   Uri-Path "share_discover"    42-byte binary payload
//	          PC -> 255.255.255.255:5700 every ~1 s
//
// PC device_discover JSON (verbatim fields):
//
//	{"capabilityBitmap":[50331712],"coapUri":"coap://192.168.1.10/device_discover",
//	 "deviceHash":"0EA37C243F60974B",
//	 "deviceId":"{\n\"UDID\": \"01234567...\"\n}",
//	 "devicename":"DESKTOP-EXAMPLE","hicomversion":"2.1.0.0","mode":1,
//	 "serviceData":"gId:52,nId:0EA37C243F60974B,nType:0C,cScore:0,nScore:14,...,
//	   account:BFDE17,coapType:1,port:58339,ipHash:805EBF20,appActive:false,
//	   sleepModeInterval:0,isCloudConn:true,coapRandom:16703,",
//	 "type":12,"wlanIp":"192.168.1.10"}
//
// Phone device_discover JSON (Mate 60 Pro):
//
//	{"deviceId":"{\"UDID\":\"FEDCBA98...\"}","devicename":"ExampleUser的Mate 60 Pro",
//	 "type":14,"mode":1,"deviceHash":"123456789012345678","serviceData":"port:45761,",
//	 "extendServiceData":"nbVer:9,OH:1,abl:31,rssi:-50","wlanIp":"192.168.1.3",
//	 "capabilityBitmap":[192],"bType":0,"bData":"","seqNo":12843}

const (
	CoAPDeviceDiscoverPort = 5684
	CoAPShareDiscoverPort  = 5700
	CoAPDeviceDiscoverPath = "device_discover"
	CoAPShareDiscoverPath  = "share_discover"
)

// CoAPDeviceType values seen in the capture.
const (
	CoAPTypePC    = 12
	CoAPTypePhone = 14
)

const (
	PCType                = 12
	PhoneType             = 14
	PCCapabilityBitmap    = 50331712 // 0x03000100: PC features (share, cast, ...)
	PhoneCapabilityBitmap = 192      // 0xC0: phone features
	HicomVersion          = "2.1.0.0"
)

// DiscoverPayload is the JSON body carried by the CoAP device_discover
// message. Field order matches the real PC beacon byte-for-byte:
// capabilityBitmap, coapUri, deviceHash, deviceId, devicename, hicomversion,
// mode, serviceData, type, wlanIp (plus phone-only fields via omitempty).
type DiscoverPayload struct {
	CapabilityBitmap  []uint32 `json:"capabilityBitmap"`
	CoAPUri           string   `json:"coapUri,omitempty"`
	DeviceHash        string   `json:"deviceHash"`
	DeviceID          string   `json:"deviceId"`
	DeviceName        string   `json:"devicename"`
	HicomVersion      string   `json:"hicomversion,omitempty"`
	Mode              int      `json:"mode"`
	ServiceData       string   `json:"serviceData"`
	ExtendServiceData string   `json:"extendServiceData,omitempty"`
	Type              int      `json:"type"`
	WLANIP            string   `json:"wlanIp"`
	BType             int      `json:"bType,omitempty"`
	BData             string   `json:"bData,omitempty"`
	SeqNo             int      `json:"seqNo,omitempty"`
}

// BuildUDID derives a deterministic 64-hex-character UDID from a seed (used
// when the user has not configured a device UDID).
func BuildUDID(seed string) string {
	h := sha256.Sum256([]byte("honshare-udid:" + seed))
	return strings.ToUpper(hex.EncodeToString(h[:]))
}

// BuildDeviceHash derives the 16-hex-character device hash from the device
// UDID exactly as HONOR does: the first 8 bytes of SHA-256(UDID), uppercase
// hex. Example PC UDID 01234567... → 0EA37C243F60974B.
func BuildDeviceHash(seed string) string {
	h := sha256.Sum256([]byte(seed))
	return strings.ToUpper(hex.EncodeToString(h[:8]))
}

// ParseUDID extracts the UDID from a deviceId JSON string like
// `{"UDID":"..."}` or a pretty-printed/escaped variant. If the string is not
// JSON it is returned trimmed of quotes/whitespace.
func ParseUDID(deviceID string) string {
	s := strings.TrimSpace(deviceID)
	var obj struct {
		UDID string `json:"UDID"`
	}
	if err := json.Unmarshal([]byte(s), &obj); err == nil && obj.UDID != "" {
		return obj.UDID
	}
	return strings.Trim(s, "\"{} \n\r\t")
}

// FormatDeviceID wraps a UDID in the JSON form used by the vendors.
func FormatDeviceID(udid string) string {
	return "{\n\"UDID\": \"" + udid + "\"\n}"
}

// ParseServiceData splits a comma-separated "key:value," list (PC style
// "gId:52,nId:...,port:58339,..." or phone style "port:45761,") into a map.
func ParseServiceData(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out
}

// PCServiceData builds the PC-style serviceData string from the fields that
// were observed in the capture. ipHash is the first 4 bytes of SHA-256(ip)
// (verified: "192.168.1.10" → 805EBF20, matching the real PC beacon).
//
// active mirrors the real PC's app state: while HONOR's share UI is in the
// foreground the beacon carries "nScore:100,...,appActive:true" (captured at
// 52.53s–65.84s in wlan_live); otherwise "nScore:14,...,appActive:false".
func PCServiceData(hash, account, ip, port string, coapRandom int, active bool) string {
	ih := sha256.Sum256([]byte(ip))
	ipHash := strings.ToUpper(hex.EncodeToString(ih[:4]))
	nScore, appActive := 14, "false"
	if active {
		nScore, appActive = 100, "true"
	}
	return fmt.Sprintf("gId:52,nId:%s,nType:0C,cScore:0,nScore:%d,EID:0,ENID:,ENSC:0,ENTY:,unLock:true,account:%s,coapType:1,port:%s,ipHash:%s,appActive:%s,sleepModeInterval:0,isCloudConn:true,coapRandom:%d,",
		hash, nScore, account, port, ipHash, appActive, coapRandom)
}

func fnv32(s string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(s))
	return h.Sum32()
}

// DevicePort returns the "port" from serviceData (0 if absent).
func (p *DiscoverPayload) DevicePort() int {
	m := ParseServiceData(p.ServiceData)
	if v, ok := m["port"]; ok {
		n, _ := strconv.Atoi(v)
		return n
	}
	return 0
}

// RealProtocolPorts extracts optional honshare real-stack ports ("dtcp" /
// "dfile") from a serviceData string. Real HONOR devices have none. Returns
// 0 when absent.
func (p *DiscoverPayload) RealProtocolPorts() (dtcp, dfile int) {
	m := ParseServiceData(p.ServiceData)
	if v, ok := m["dtcp"]; ok {
		dtcp, _ = strconv.Atoi(v)
	}
	if v, ok := m["dfile"]; ok {
		dfile, _ = strconv.Atoi(v)
	}
	return dtcp, dfile
}

// ToDeviceInfo converts a discover payload into the internal DeviceInfo.
func (p *DiscoverPayload) ToDeviceInfo(ip string) DeviceInfo {
	udid := ParseUDID(p.DeviceID)
	summary := p.DeviceHash
	if summary == "" {
		summary = BuildDeviceHash(udid)
	}
	port := p.DevicePort()
	if port == 0 {
		port = DefaultTCPPort
	}
	dt := DevicePC
	switch p.Type {
	case PhoneType:
		dt = DevicePhone
	case PCType:
		dt = DevicePC
	}
	dtcp, dfile := p.RealProtocolPorts()
	var devHash string
	if p.ExtendServiceData != "" {
		extMap := ParseServiceData(p.ExtendServiceData)
		if s := strings.TrimSpace(extMap["summary"]); len(s) == 40 {
			devHash = strings.ToUpper(s)
		}
	}
	return DeviceInfo{
		Magic:        UDPMagic,
		Summary:      summary,
		Nickname:     p.DeviceName,
		BtName:       p.DeviceName,
		DeviceType:   dt,
		Port:         port,
		ShareProto:   ShareProto,
		ProtoVersion: ProtoVersion,
		OS:           strings.Trim(p.ExtendServiceData, ","),
		IP:           ip,
		UDID:         udid,
		DeviceHash:   devHash,
		Capability:   first(p.CapabilityBitmap),
		DTCPPort:     dtcp,
		DFilePort:    dfile,
	}
}

// primaryKey is the device-table key. HONOR phones and tablets can share the
// same 16-hex deviceHash (both a Mate 60 Pro and a MatePad Pro advertised
// "123456789012345678" in the capture), so the UDID is used as the key when
// available: it is unique per device and stable across beacons.
func (p *DiscoverPayload) primaryKey() string {
	udid := ParseUDID(p.DeviceID)
	if udid != "" {
		return udid
	}
	if p.DeviceHash != "" {
		return p.DeviceHash
	}
	return p.DeviceName
}

// primaryKeyFor builds the same key for an already-converted DeviceInfo.
func primaryKeyFor(d DeviceInfo) string {
	if d.UDID != "" {
		return d.UDID
	}
	if d.DeviceType == DevicePC && len(d.Summary) == 32 {
		return d.Summary
	}
	return d.Summary
}

func first(v []uint32) uint32 {
	if len(v) == 0 {
		return 0
	}
	return v[0]
}

// NewPCPayload builds the PC-style full device_discover payload (541 bytes
// for the captured PC, sent every second from an ephemeral source port).
func NewPCPayload(deviceName, udid, wlanIP, port string, seq int) DiscoverPayload {
	hash := BuildDeviceHash(udid)
	return DiscoverPayload{
		CapabilityBitmap: []uint32{PCCapabilityBitmap},
		CoAPUri:          "coap://" + wlanIP + "/" + CoAPDeviceDiscoverPath,
		DeviceHash:       hash,
		DeviceID:         FormatDeviceID(udid),
		DeviceName:       deviceName,
		HicomVersion:     HicomVersion,
		Mode:             1,
		ServiceData:      PCServiceData(hash, "BFDE17", wlanIP, port, 16703, false),
		WLANIP:           wlanIP,
		Type:             PCType,
	}
}

// NewPCCompactPayload builds the PC's second, compact device_discover beacon
// (298 bytes, sent right after the full one from a second source port). It
// carries capabilityBitmap [0], an empty deviceHash, a pretty-printed
// deviceId JSON and serviceData "port:<port>,castPlus:cust".
func NewPCCompactPayload(deviceName, udid, wlanIP, port string) DiscoverPayload {
	return DiscoverPayload{
		CapabilityBitmap: []uint32{0},
		DeviceHash:       "",
		DeviceID:         FormatDeviceID(udid),
		DeviceName:       deviceName,
		HicomVersion:     HicomVersion,
		Mode:             1,
		ServiceData:      "port:" + port + ",castPlus:cust",
		WLANIP:           wlanIP,
		Type:             PCType,
	}
}

// MarshalCompact renders the compact beacon JSON byte-identical to the
// captured PC's pretty-printed body (one field per line, 2-space indent
// avoided: the capture uses no indent, keys at column 0 inside braces).
func (p DiscoverPayload) MarshalCompact() []byte {
	// Captured layout:
	// {\n"capabilityBitmap": [\n0\n],\n"deviceHash": "",\n"deviceId": "...",\n
	// "devicename": "...",\n"hicomversion": "2.1.0.0",\n"mode": 1,\n
	// "serviceData": "port:58339,castPlus:cust",\n"type": 12,\n"wlanIp": "..."\n}
	idJSON, _ := json.Marshal(p.DeviceID)
	nameJSON, _ := json.Marshal(p.DeviceName)
	sdJSON, _ := json.Marshal(p.ServiceData)
	var b strings.Builder
	b.WriteString("{\n\"capabilityBitmap\": [\n0\n],\n\"deviceHash\": \"\",\n")
	b.WriteString("\"deviceId\": ")
	b.Write(idJSON)
	b.WriteString(",\n\"devicename\": ")
	b.Write(nameJSON)
	b.WriteString(",\n\"hicomversion\": \"")
	b.WriteString(HicomVersion)
	b.WriteString("\",\n\"mode\": 1,\n\"serviceData\": ")
	b.Write(sdJSON)
	b.WriteString(",\n\"type\": 12,\n\"wlanIp\": ")
	b.WriteString(sdJSONIP(p.WLANIP))
	b.WriteString("\n}")
	return []byte(b.String())
}

func sdJSONIP(ip string) string {
	b, _ := json.Marshal(ip)
	return string(b)
}

// NewPhonePayload builds a phone-style device_discover payload (useful for
// tests and for impersonating a phone).
func NewPhonePayload(deviceName, udid, wlanIP, port string, seq int) DiscoverPayload {
	return DiscoverPayload{
		DeviceID:          "{\"UDID\":\"" + udid + "\"}",
		DeviceName:        deviceName,
		Type:              PhoneType,
		Mode:              1,
		DeviceHash:        BuildDeviceHash(udid),
		ServiceData:       "port:" + port + ",",
		ExtendServiceData: "nbVer:9,OH:1,abl:31,rssi:-50",
		WLANIP:            wlanIP,
		CapabilityBitmap:  []uint32{PhoneCapabilityBitmap},
		BType:             0,
		BData:             "",
		SeqNo:             seq,
	}
}

// ShareDiscover is the decoded 42-byte binary payload carried by the
// share_discover CoAP GET (UDP 5700). Field boundaries come from the capture
// of the PC beacon; the trailing part is the device name in ASCII:
//
//	7f 19 53 00 59 61 70 01 00 71 01 00 72 05 "HONOR" 73 06 <6 bytes>
//	44 "DESKTOP-EXAMPLE"
type ShareDiscover struct {
	Header []byte // raw fixed prefix (bytes 0..13) preserved on encode
	Tag    string // "HONOR"
	Token  []byte // 6 bytes following tag
	Name   string // device name
}

const shareDiscoverLen = 42

// ParseShareDiscover decodes the observed share_discover payload. The wire
// payload is the 42-byte record encoded as 84 ASCII hex characters (captured
// verbatim on the wire: "7F19530059617001..."). It is hex-decoded here; if
// the input is already binary it is used as-is.
func ParseShareDiscover(b []byte) (*ShareDiscover, error) {
	// The vendor sends the payload as an ASCII hex string.
	if len(b) >= 4 && isHexASCII(b) {
		if raw, err := hex.DecodeString(string(b)); err == nil {
			b = raw
		}
	}
	if len(b) < 14 || len(b) > 128 {
		return nil, fmt.Errorf("share_discover: bad length %d", len(b))
	}
	if b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	if b[0] != 0x7f {
		return nil, fmt.Errorf("share_discover: bad magic 0x%02x", b[0])
	}
	// Fixed layout observed (42 bytes total for a 15-char name):
	//   [0..12]  13-byte header: 7f 19 53 00 59 61 70 01 00 71 01 00 72
	//   [13]     0x05 = length of "HONOR"
	//   [14..18] "HONOR"
	//   [19]     0x73
	//   [20]     0x06 = length of the 6-byte token
	//   [21..26] token
	//   [27..]   device name (ASCII, runs to the end)
	sd := &ShareDiscover{}
	if len(b) >= 27 && b[13] == 0x05 && string(b[14:19]) == "HONOR" {
		sd.Header = append([]byte(nil), b[:13]...)
		sd.Tag = string(b[14:19])
		if b[20] == 0x06 && len(b) >= 27 {
			sd.Token = append([]byte(nil), b[21:27]...)
			sd.Name = string(b[27:])
		} else {
			sd.Name = string(b[21:])
		}
		return sd, nil
	}
	// Unknown but well-formed: keep raw and name = printable tail.
	sd.Header = append([]byte(nil), b...)
	return sd, nil
}

// isHexASCII reports whether b is entirely ASCII hex digits with even length.
func isHexASCII(b []byte) bool {
	if len(b)%2 != 0 {
		return false
	}
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// EncodeWire returns the payload as sent by the vendor (ASCII hex of the
// 42-byte binary record).
func (sd *ShareDiscover) EncodeWire() []byte {
	return []byte(strings.ToUpper(hex.EncodeToString(sd.Encode())))
}

// Encode rebuilds the binary share_discover payload.
func (sd *ShareDiscover) Encode() []byte {
	if sd.Tag == "HONOR" && len(sd.Header) == 13 && len(sd.Token) == 6 {
		out := make([]byte, 0, 27+len(sd.Name))
		out = append(out, sd.Header...)
		out = append(out, 0x05)
		out = append(out, []byte(sd.Tag)...)
		out = append(out, 0x73, 0x06)
		out = append(out, sd.Token...)
		out = append(out, []byte(sd.Name)...)
		return out
	}
	return append([]byte(nil), sd.Header...)
}

// BuildShareDiscover creates the PC share_discover beacon with a fixed
// prefix (matching the captured device) and the local name.
func BuildShareDiscover(name string) *ShareDiscover {
	// Fixed prefix bytes from the captured PC beacon (bytes 0..12).
	hdr := []byte{0x7f, 0x19, 0x53, 0x00, 0x59, 0x61, 0x70, 0x01, 0x00, 0x71, 0x01, 0x00, 0x72}
	return &ShareDiscover{
		Header: hdr,
		Tag:    "HONOR",
		Token:  []byte{0x7e, 0x91, 0xa9, 0xa9, 0x14, 0xdd},
		Name:   name,
	}
}
