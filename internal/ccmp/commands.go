package ccmp

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ResourceCommand IDs (CCMP module 4).
const (
	ResCmdNegoReq          uint32 = 1
	ResCmdNegoResp         uint32 = 2
	ResCmdSocketCreateReq  uint32 = 3
	ResCmdSocketCreateResp uint32 = 4
	ResCmdKeepAlive        uint32 = 5
	ResCmdNegoResult       uint32 = 7

	ChannelIDBLE uint32 = 1
	ChannelIDP2P uint32 = 3

	// Wi-Fi Direct negotiated roles carried in CMD_DATA_CHANNEL_NEGOTIATION_RESP/RESULT.
	P2pRoleGO byte = 1
	P2pRoleGC byte = 2
)

// WifiP2pCommand IDs (CCMP module 33 / 0x21).
const (
	P2pCmdGetGcMacReq    uint32 = 1
	P2pCmdGetGcMacResp   uint32 = 2
	P2pCmdSendGcInfo     uint32 = 3
	P2pCmdReqJoinIn      uint32 = 4
	P2pCmdDisconnectReq  uint32 = 5
	P2pCmdDisconnectResp uint32 = 6
	P2pCmdLinkReuseReq   uint32 = 7
	P2pCmdLinkReuseResp  uint32 = 8
	P2pCmdSendPcSummary  uint32 = 9
	P2pCmdNegoResultDFX  uint32 = 15
)

// EncodeResourceCmd packs [EA(cmd)] [EA(len(val))] [val].
func EncodeResourceCmd(cmd uint32, val []byte) []byte {
	return EncodeEATLV(cmd, val)
}

// ParseResourceCmd parses the outer [EA(cmd)] [EA(len)] [val] of a module 4 payload.
func ParseResourceCmd(payload []byte) (uint32, []byte, error) {
	tlvs, err := DecodeEATLVs(payload)
	if err != nil {
		return 0, nil, err
	}
	if len(tlvs) == 0 {
		return 0, nil, errors.New("ccmp: empty resource command")
	}
	return tlvs[0].Tag, tlvs[0].Value, nil
}

// P2pAbility holds parsed fields from a peer's CMD_DATA_CHANNEL_NEGOTIATION_REQ (cmd=1).
type P2pAbility struct {
	BusinessID     uint32
	BusinessType   uint32
	ReqChannel     uint32
	CanBeGO        bool
	CanBeGC        bool
	Supports5G     bool
	Supports5GP2   bool
	SupportsRSDB   bool
	APFreq         uint32
	ActualRole     uint32
	GroupFreq      uint32
	PeerIsHuawei   bool   // tag 12 != 0 ("peer dev H device") or tag 15 == 1
	PeerBLESummary string // optional 12-hex summary from tag 13 (HarmonyOS v5)
}

// ParseNegoReq decodes CMD_DATA_CHANNEL_NEGOTIATION_REQ value bytes.
// Supports both classic [EA(reqChannel)] [EA-TLV(chId, body)...] and
// HarmonyOS CCMP v5 [EA(bizId)] [EA(bizType)] [EA(reqChannel)] [EA-TLV(chId, body)...].
func ParseNegoReq(val []byte) (*P2pAbility, error) {
	if len(val) == 0 {
		return nil, errors.New("ccmp: empty nego req")
	}
	ab := &P2pAbility{}

	// Helper to test if val[start:] is a valid sequence of channel EA-TLVs ending at len(val).
	parseChannelTLVs := func(start int) (foundP2P bool, bodies [][]byte) {
		off := start
		count := 0
		for off < len(val) {
			chID, n1, err := DecodeEA(val[off:])
			if err != nil {
				return false, nil
			}
			off += n1
			chLen, n2, err := DecodeEA(val[off:])
			if err != nil || chLen == 0 || off+n2+int(chLen) > len(val) {
				return false, nil
			}
			off += n2
			body := val[off : off+int(chLen)]
			off += int(chLen)
			count++
			if chID == ChannelIDP2P {
				foundP2P = true
				bodies = append(bodies, body)
			}
		}
		if off != len(val) || count == 0 {
			return false, nil
		}
		return foundP2P, bodies
	}

	// Read up to 4 leading EA values and detect where the channel EA-TLV list begins.
	var hdrVals []uint32
	var hdrEnds []int
	off := 0
	for len(hdrVals) < 4 && off < len(val) {
		v, n, err := DecodeEA(val[off:])
		if err != nil {
			break
		}
		off += n
		hdrVals = append(hdrVals, v)
		hdrEnds = append(hdrEnds, off)
	}
	if len(hdrVals) == 0 {
		return nil, ErrIncomplete
	}

	// Prefer HarmonyOS v5 3-field header [bizId, bizType, reqChannel] or classic 1-field [reqChannel]
	// whichever aligns cleanly with EA-TLVs reaching the exact end of val.
	matchedIdx := -1
	var p2pBodies [][]byte
	for _, idx := range []int{0, 2, 1, 3} {
		if idx >= len(hdrEnds) {
			continue
		}
		if ok, bodies := parseChannelTLVs(hdrEnds[idx]); ok {
			matchedIdx = idx
			p2pBodies = bodies
			break
		}
	}

	switch matchedIdx {
	case 2:
		ab.BusinessID = hdrVals[0]
		ab.BusinessType = hdrVals[1]
		ab.ReqChannel = hdrVals[2]
	case 1:
		ab.BusinessID = hdrVals[0]
		ab.ReqChannel = hdrVals[1]
	default:
		ab.ReqChannel = hdrVals[0]
		if matchedIdx < 0 {
			// Best-effort fallback from offset hdrEnds[0]
			pos := hdrEnds[0]
			for pos < len(val) {
				chID, n1, err := DecodeEA(val[pos:])
				if err != nil {
					break
				}
				pos += n1
				chLen, n2, err := DecodeEA(val[pos:])
				if err != nil || pos+n2+int(chLen) > len(val) {
					break
				}
				pos += n2
				body := val[pos : pos+int(chLen)]
				pos += int(chLen)
				if chID == ChannelIDP2P {
					p2pBodies = append(p2pBodies, body)
				}
			}
		}
	}

	for _, body := range p2pBodies {
		parseP2pAbilityBody(body, ab)
	}
	return ab, nil
}

func parseP2pAbilityBody(body []byte, ab *P2pAbility) {
	// Real Mate 60 Pro CCMP v5 ability body (48 bytes):
	//   8e 80 (tag14=0), 8f 81 (tag15=1), 81 80 (go=0), 82 80 (gc=0),
	//   83 81 (5G=1), 84 81 (5GP2=1), 86 81 (RSDB=1),
	//   8c 7f bf (tag12=8191 -> "peer dev H device"),
	//   85 7f 83 (tag5=511 channel mask EA),
	//   87 64 a8 (tag7=5220 APFreq MHz),
	//   89 80 (tag9=0), 8b 80 (tag11=0), 8a 80 (tag10=0),
	//   91 81 (tag17=1), 92 80 (tag18=0),
	//   8d 0d <6B BLE summary><6B token><1B> (tag13 raw length-prefixed).
	off := 0
	for off < len(body) {
		tag, n, err := DecodeEA(body[off:])
		if err != nil {
			break
		}
		off += n
		if off >= len(body) {
			break
		}
		switch tag {
		case 13:
			// HarmonyOS v5 peer identity block: 1-byte raw length (e.g. 0x0d = 13) + bytes
			// (first 6 bytes are the peer's BLE summary).
			l := int(body[off])
			if l&0x80 != 0 {
				// EA-encoded length fallback
				v, n2, err := DecodeEA(body[off:])
				if err != nil || off+n2+int(v) > len(body) {
					return
				}
				raw := body[off+n2 : off+n2+int(v)]
				if len(raw) >= 6 {
					ab.PeerBLESummary = strings.ToUpper(hex.EncodeToString(raw[:6]))
				}
				off += n2 + int(v)
			} else {
				if off+1+l > len(body) {
					return
				}
				raw := body[off+1 : off+1+l]
				if len(raw) >= 6 {
					ab.PeerBLESummary = strings.ToUpper(hex.EncodeToString(raw[:6]))
				}
				off += 1 + l
			}
		case 0x77, 0x78:
			l, n2, err := DecodeEA(body[off:])
			if err != nil || off+n2+int(l) > len(body) {
				return
			}
			off += n2 + int(l)
		default:
			v, n2, err := DecodeEA(body[off:])
			if err != nil {
				return
			}
			off += n2
			switch tag {
			case 1:
				ab.CanBeGO = v != 0
			case 2:
				ab.CanBeGC = v != 0
			case 3:
				ab.Supports5G = v != 0
			case 4:
				ab.Supports5GP2 = v != 0
			case 6:
				ab.SupportsRSDB = v != 0
			case 7:
				ab.APFreq = v
			case 9:
				ab.ActualRole = v
			case 11:
				ab.GroupFreq = v
			case 12:
				// Tag 12 indicates a Huawei / HarmonyOS peer device.
				if v != 0 {
					ab.PeerIsHuawei = true
				}
			case 15:
				// Mate 60 Pro sends tag 14=0, tag 15=1 for HarmonyOS/Huawei peer.
				if v == 1 {
					ab.PeerIsHuawei = true
				}
			}
		}
	}
}

// EncodeNegoResp encodes CMD_DATA_CHANNEL_NEGOTIATION_RESP (cmd=2) for HONOR peers:
//
//	[EA(reqChannel)] [EA(acceptStatus=1)] [EA-TLV(3, [roleByte] || EA(freq) || EA(3) || EA(0))]
func EncodeNegoResp(reqChannel uint32, role byte, freq uint32) []byte {
	eval := make([]byte, 0, 12)
	eval = append(eval, role)
	eval = append(eval, EncodeEA(freq)...)
	eval = append(eval, EncodeEA(3)...) // ABILITY_TYPE_WIDE_BAND_WIDTH
	eval = append(eval, EncodeEA(0)...)

	val := make([]byte, 0, 24)
	val = append(val, EncodeEA(reqChannel)...)
	val = append(val, EncodeEA(1)...) // acceptStatus = 1 (accepted)
	val = append(val, EncodeEATLV(ChannelIDP2P, eval)...)
	return EncodeResourceCmd(ResCmdNegoResp, val)
}

// EncodeNegoResult encodes CMD_DATA_CHANNEL_NEGOTIATION_RESULT (cmd=7):
//
//	[EA(3)] [EA(1)] [EA-TLV(3, [roleByte] || EA(freq))]
func EncodeNegoResult(role byte, freq uint32) []byte {
	eval := append([]byte{role}, EncodeEA(freq)...)
	val := make([]byte, 0, 16)
	val = append(val, EncodeEA(ChannelIDP2P)...)
	val = append(val, EncodeEA(1)...)
	val = append(val, EncodeEATLV(ChannelIDP2P, eval)...)
	return EncodeResourceCmd(ResCmdNegoResult, val)
}

// SocketCreateReq represents CMD_SOCKET_CREATE_REQ (mod=4, cmd=3).
type SocketCreateReq struct {
	BusinessID   uint32
	BusinessType uint32
	Tag          string // "DTCP:Cmd" or "DTCP:Data"
	ChannelID    uint32 // 3 (P2P)
	UUID         string
}

// EncodeSocketCreateReq builds a mod=4 cmd=3 payload.
func EncodeSocketCreateReq(r SocketCreateReq) []byte {
	if r.BusinessID == 0 {
		r.BusinessID = 1
	}
	if r.BusinessType == 0 {
		r.BusinessType = 1
	}
	if r.ChannelID == 0 {
		r.ChannelID = ChannelIDP2P
	}
	val := make([]byte, 0, 32)
	val = append(val, EncodeEA(r.BusinessID)...)
	val = append(val, EncodeEA(r.BusinessType)...)
	val = append(val, EncodeEA(uint32(len(r.Tag)))...)
	val = append(val, []byte(r.Tag)...)
	val = append(val, EncodeEA(r.ChannelID)...)
	val = append(val, EncodeEA(uint32(len(r.UUID)))...)
	val = append(val, []byte(r.UUID)...)
	return EncodeResourceCmd(ResCmdSocketCreateReq, val)
}

// ParseSocketCreateReq decodes the value bytes of mod=4 cmd=3.
func ParseSocketCreateReq(val []byte) (*SocketCreateReq, error) {
	off := 0
	readEA := func() (uint32, error) {
		v, n, err := DecodeEA(val[off:])
		if err != nil {
			return 0, err
		}
		off += n
		return v, nil
	}
	readStr := func() (string, error) {
		l, err := readEA()
		if err != nil {
			return "", err
		}
		if off+int(l) > len(val) {
			return "", ErrIncomplete
		}
		s := string(val[off : off+int(l)])
		off += int(l)
		return s, nil
	}
	bizID, err := readEA()
	if err != nil {
		return nil, err
	}
	bizType, err := readEA()
	if err != nil {
		return nil, err
	}
	tag, err := readStr()
	if err != nil {
		return nil, err
	}
	chID, err := readEA()
	if err != nil {
		return nil, err
	}
	uuid := ""
	if off < len(val) {
		uuid, _ = readStr()
	}
	return &SocketCreateReq{
		BusinessID:   bizID,
		BusinessType: bizType,
		Tag:          tag,
		ChannelID:    chID,
		UUID:         uuid,
	}, nil
}

// SocketCreateResp represents CMD_SOCKET_CREATE_RESP (mod=4, cmd=4).
type SocketCreateResp struct {
	Result       uint32 // 0 = success
	Port         uint32 // ephemeral TCP port on receiver
	BusinessID   uint32
	BusinessType uint32
	Tag          string
	ChannelID    uint32
}

// EncodeSocketCreateResp builds a mod=4 cmd=4 payload.
func EncodeSocketCreateResp(r SocketCreateResp) []byte {
	if r.BusinessID == 0 {
		r.BusinessID = 1
	}
	if r.BusinessType == 0 {
		r.BusinessType = 1
	}
	if r.ChannelID == 0 {
		r.ChannelID = ChannelIDP2P
	}
	val := make([]byte, 0, 32)
	val = append(val, EncodeEA(r.Result)...)
	val = append(val, EncodeEA(r.Port)...)
	val = append(val, EncodeEA(r.BusinessID)...)
	val = append(val, EncodeEA(r.BusinessType)...)
	val = append(val, EncodeEA(uint32(len(r.Tag)))...)
	val = append(val, []byte(r.Tag)...)
	val = append(val, EncodeEA(r.ChannelID)...)
	val = append(val, EncodeEA(0)...)
	return EncodeResourceCmd(ResCmdSocketCreateResp, val)
}

// ParseSocketCreateResp decodes the value bytes of mod=4 cmd=4.
func ParseSocketCreateResp(val []byte) (*SocketCreateResp, error) {
	off := 0
	readEA := func() (uint32, error) {
		v, n, err := DecodeEA(val[off:])
		if err != nil {
			return 0, err
		}
		off += n
		return v, nil
	}
	res, err := readEA()
	if err != nil {
		return nil, err
	}
	port, err := readEA()
	if err != nil {
		return nil, err
	}
	bizID, err := readEA()
	if err != nil {
		return nil, err
	}
	bizType, err := readEA()
	if err != nil {
		return nil, err
	}
	tagLen, err := readEA()
	if err != nil {
		return nil, err
	}
	if off+int(tagLen) > len(val) {
		return nil, ErrIncomplete
	}
	tag := string(val[off : off+int(tagLen)])
	off += int(tagLen)
	chID := ChannelIDP2P
	if off < len(val) {
		if v, err := readEA(); err == nil {
			chID = v
		}
	}
	return &SocketCreateResp{
		Result:       res,
		Port:         port,
		BusinessID:   bizID,
		BusinessType: bizType,
		Tag:          tag,
		ChannelID:    chID,
	}, nil
}

// EncodeP2pCmd encodes a WifiP2pCommand (mod=33): [EA(cmd)] [EA(len(s))] [s].
func EncodeP2pCmd(cmd uint32, text string) []byte {
	return EncodeEATLV(cmd, []byte(text))
}

// ParseP2pCmd decodes a WifiP2pCommand (mod=33) payload.
func ParseP2pCmd(payload []byte) (uint32, string, error) {
	tlvs, err := DecodeEATLVs(payload)
	if err != nil {
		return 0, "", err
	}
	if len(tlvs) == 0 {
		return 0, "", errors.New("ccmp: empty p2p command")
	}
	return tlvs[0].Tag, string(tlvs[0].Value), nil
}

// FormatGcInfoHuawei formats CMD_SEND_GC_INFO (mod=33, cmd=3) for Huawei/HarmonyOS peers:
//
//	<goIP>##<ssid>\n<p2pMac_lower>\n<passphrase>\n<freq>##version:3##<tcpPort>
func FormatGcInfoHuawei(goIP, ssid, p2pMac, passphrase string, freq, tcpPort int) string {
	return fmt.Sprintf("%s##%s\n%s\n%s\n%d##version:3##%d",
		goIP, ssid, strings.ToLower(p2pMac), passphrase, freq, tcpPort)
}

// FormatGcInfoHonor formats CMD_SEND_GC_INFO (mod=33, cmd=3) for HONOR peers:
//
//	<gcIP>##<ssid>\n<p2pMac_lower>\n<passphrase>\n<freq>\n1##version:3##<tcpPort>##0
func FormatGcInfoHonor(gcIP, ssid, p2pMac, passphrase string, freq, tcpPort int) string {
	return fmt.Sprintf("%s##%s\n%s\n%s\n%d\n1##version:3##%d##0",
		gcIP, ssid, strings.ToLower(p2pMac), passphrase, freq, tcpPort)
}

// GcInfo holds parsed Wi-Fi Direct GO credentials sent by a peer over
// CMD_SEND_GC_INFO (mod=33, cmd=3) when the local PC acts as Wi-Fi GC.
type GcInfo struct {
	GoIP        string
	SSID        string
	P2pMac      string
	Passphrase  string
	Freq        int
	TCPPort     int
	Version     string
	HonorFormat bool
}

// ParseGcInfo parses both Huawei and HONOR CMD_SEND_GC_INFO payloads.
func ParseGcInfo(text string) (*GcInfo, error) {
	parts := strings.Split(strings.TrimSpace(text), "##")
	if len(parts) < 4 {
		return nil, fmt.Errorf("ccmp: invalid gc info format (%d sections)", len(parts))
	}
	goIP := strings.TrimSpace(parts[0])
	lines := strings.Split(strings.ReplaceAll(parts[1], "\r\n", "\n"), "\n")
	if len(lines) < 4 {
		return nil, fmt.Errorf("ccmp: invalid gc info credentials (%d lines)", len(lines))
	}
	freq, err := strconv.Atoi(strings.TrimSpace(lines[3]))
	if err != nil {
		return nil, fmt.Errorf("ccmp: invalid gc info freq %q: %w", lines[3], err)
	}
	port, err := strconv.Atoi(strings.TrimSpace(parts[3]))
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("ccmp: invalid gc info port %q", parts[3])
	}
	info := &GcInfo{
		GoIP:        goIP,
		SSID:        strings.TrimSpace(lines[0]),
		P2pMac:      strings.ToLower(strings.TrimSpace(lines[1])),
		Passphrase:  strings.TrimSpace(lines[2]),
		Freq:        freq,
		TCPPort:     port,
		Version:     strings.TrimSpace(parts[2]),
		HonorFormat: len(lines) >= 5 || len(parts) >= 5,
	}
	if info.GoIP == "" || info.SSID == "" || info.Passphrase == "" {
		return nil, errors.New("ccmp: gc info missing required ip/ssid/passphrase")
	}
	return info, nil
}
