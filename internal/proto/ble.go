package proto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"unicode/utf8"
)

// HONOR / Huawei Share BLE advertisement constants and wire codecs.
const (
	BLECompanyHuawei uint16 = 0x027D
	BLECompanyHonor  uint16 = 0x09C6
	BLEServiceFE35   uint16 = 0xFE35

	// Primary discovery header byte (MfgData[0]) and ServiceData header byte.
	BLEAdvTypeDiscoverMfg byte = 0x0E
	BLEAdvTypeDiscoverSvc byte = 0x0F
	BLEAdvTypeSecureMfg   byte = 0x1F
	BLEAdvTypeSecureMfg1E byte = 0x1E
	BLEAdvTypeSecureSvc   byte = 0x2F

	// PC advertisement capability flag profiles:
	//   - 0x5389: HONOR Share PC profile (nbVer=9, bit7=1)
	//   - 0x53F8: Huawei Share PC profile (5G + NoGC capability bits 0xF8)
	//   - 0x5289: Huawei Share legacy PC variant
	BLEFlagsHonorPC         uint16 = 0x5389
	BLEFlagsHuaweiPCManager uint16 = 0x53F8
	BLEFlagsHuaweiPC        uint16 = 0x5289

	// Supported multi-stack protocol profiles.
	StackDual   = "dual"
	StackHonor  = "honor"
	StackHuawei = "huawei"
)

// DefaultPCBusinessData advertises HONOR/HUAWEI Share publish+subscribe (01 00 01 | 01 00 01).
var DefaultPCBusinessData = [6]byte{0x01, 0x00, 0x01, 0x01, 0x00, 0x01}

// PublishOnlyPCBusinessData advertises HONOR/HUAWEI Share publish-only (00 00 00 | 01 00 01),
// matching Huawei/HONOR devices waiting to receive transfers.
var PublishOnlyPCBusinessData = [6]byte{0x00, 0x00, 0x00, 0x01, 0x00, 0x01}

// BLEMfg represents one BLE Manufacturer Specific Data block.
type BLEMfg struct {
	Company uint16
	Data    []byte
}

// BLESection represents one BLE AD DataSection (e.g. 0x16 Service Data).
type BLESection struct {
	Type byte
	Data []byte
}

// BLEAdvInfo holds decoded HONOR/HUAWEI Share BLE discovery fields.
type BLEAdvInfo struct {
	CompanyID    uint16
	Flags        uint16
	NearbyVer    int
	BusinessData [6]byte
	IsShare      bool
	IsPublish    bool   // true when Publish [3:6] advertises Share (01 00 01)
	Summary      string // 12 uppercase hex chars (6 bytes)
	AccountHash  []byte // optional TLV type=1
	DeviceName   string // UTF-8 from 0xFE35 ServiceData TLV type=3
	AbilityData  []byte // optional TLV type=4
	DeviceHash   []byte // 20-byte RSA pubkey hash from Secure Adv (0x1E/0x1F)
	DeviceIDPref []byte // 8-byte prefix from Secure ServiceData (0x2F)
	DeviceType   int    // DevicePhone / DevicePC / DevicePad
	IsHuawei     bool   // true for Huawei/HarmonyOS peers (ConnectingDevType=2)
}

// Summary6Bytes converts a hex summary (12 or 32 hex chars) into 6 bytes.
func Summary6Bytes(summaryHex string) [6]byte {
	var out [6]byte
	clean := strings.TrimSpace(summaryHex)
	b, err := hex.DecodeString(clean)
	if err == nil && len(b) >= 6 {
		copy(out[:], b[:6])
		return out
	}
	h := sha256.Sum256([]byte(summaryHex))
	copy(out[:], h[:6])
	return out
}

// Summary12Hex returns the canonical 12-char uppercase hex summary used in BLE & CCMP.
func Summary12Hex(summaryHex string) string {
	b := Summary6Bytes(summaryHex)
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// EncodeBLEMfgAdv builds the 16-byte ManufacturerData payload for company 0x027D (or 0x09C6):
//
//	[0x0E] [flagsHi] [flagsLo] [6B businessData] [0x06 (type=0,len=6)] [6B summary]
func EncodeBLEMfgAdv(summaryHex string, flags uint16, bizData [6]byte) []byte {
	if flags == 0 {
		flags = BLEFlagsHonorPC
	}
	sum6 := Summary6Bytes(summaryHex)
	out := make([]byte, 0, 16)
	out = append(out, BLEAdvTypeDiscoverMfg, byte(flags>>8), byte(flags))
	out = append(out, bizData[:]...)
	out = append(out, 0x06) // compact TLV: (type=0 << 5) | len=6
	out = append(out, sum6[:]...)
	return out
}

// EncodeBLEMfgAdvWithName appends compact TLV type=3 (UTF-8 DeviceName) directly
// inside the 0x0E payload so a single BLE packet carries flags + businessData +
// summary + name (e.g. maxNameBytes=7 -> 24B MfgData -> 28B AD + 3B Flags = 31B
// legacy packet; maxNameBytes=1 -> 18B GATT ServiceData).
func EncodeBLEMfgAdvWithName(summaryHex string, flags uint16, bizData [6]byte, deviceName string, maxNameBytes int) []byte {
	out := EncodeBLEMfgAdv(summaryHex, flags, bizData)
	if maxNameBytes <= 0 {
		return out
	}
	if maxNameBytes > 24 {
		maxNameBytes = 24
	}
	name := truncateUTF8(deviceName, maxNameBytes)
	if name == "" {
		return out
	}
	nb := []byte(name)
	out = append(out, byte((3<<5)|(len(nb)&0x1F)))
	out = append(out, nb...)
	return out
}

// EncodeBLESvcData builds the ServiceData payload (excluding the 2-byte 0xFE35 UUID prefix):
//
//	[0x0F] [(3<<5)|len(name)] [UTF-8 name bytes]
//
// Truncates safely at UTF-8 rune boundaries so the total AD section fits inside a 31-byte legacy packet.
func EncodeBLESvcData(deviceName string) []byte {
	return EncodeBLESvcDataMax(deviceName, 22)
}

// EncodeBLESvcDataMax builds the 0x0F ServiceData payload limiting the UTF-8 name
// to maxNameBytes (e.g. 16 bytes so total ServiceData <= 18 bytes for Windows 11
// GattServiceProviderAdvertisingParameters.ServiceData).
func EncodeBLESvcDataMax(deviceName string, maxNameBytes int) []byte {
	if maxNameBytes <= 0 || maxNameBytes > 22 {
		maxNameBytes = 22
	}
	name := truncateUTF8(deviceName, maxNameBytes)
	if name == "" {
		name = "HonShare-PC"
		if len(name) > maxNameBytes {
			name = name[:maxNameBytes]
		}
	}
	nb := []byte(name)
	out := make([]byte, 2+len(nb))
	out[0] = BLEAdvTypeDiscoverSvc
	out[1] = byte((3 << 5) | (len(nb) & 0x1F))
	copy(out[2:], nb)
	return out
}

// A Huawei phone may display TLV2 + "的" + TLV3. Omitting TLV2
// preserves the standalone device name when there is no distinct owner.
func encodeShareNames(nick, device string, extended bool) []byte {
	nick, device = strings.TrimSpace(nick), strings.TrimSpace(device)
	if device == "" {
		device = nick
	}
	if device == "" {
		device = "HonShare-PC"
	}
	if strings.EqualFold(nick, device) {
		nick = ""
	}
	// A legacy SCAN_RSP can fit 27 bytes after AD type and UUID. Two
	// names share 24 UTF-8 bytes after the header and length octets.
	if extended {
		nick = truncateUTF8(nick, 24)
		device = truncateUTF8(device, 24)
	} else if nick == "" {
		device = truncateUTF8(device, 25)
	} else if len(nick)+len(device) > 24 {
		nick = truncateUTF8(nick, max(12, 24-len(device)))
		device = truncateUTF8(device, 24-len(nick))
	}
	out := []byte{BLEAdvTypeDiscoverSvc}
	if nick != "" && !strings.EqualFold(nick, device) {
		out = append(out, byte(2<<5|len(nick)))
		out = append(out, nick...)
	}
	out = append(out, byte(3<<5|len(device)))
	return append(out, device...)
}

// EncodeBLEExtendedNames uses separate budgets for BLE 5 advertising.
func EncodeBLEExtendedNames(nick, bt string) []byte {
	return encodeShareNames(nick, bt, true)
}

// EncodeBLESvcDataHuawei fits the optional nickname and mandatory device
// name into one legacy scan response.
func EncodeBLESvcDataHuawei(nickName, btName string) []byte {
	return encodeShareNames(nickName, btName, false)
}

// EncodeBLESecure1E builds the Huawei Share 0x1E Secure Discovery ManufacturerData payload:
//
//	[0x1E] [0xF4 (type=7, len=20)] [20-byte RSA HMAC-SHA256 hash]
func EncodeBLESecure1E(rsaPubDER []byte) []byte {
	dh := BLEDeviceHash(rsaPubDER)
	if len(dh) != 20 {
		return nil
	}
	out := make([]byte, 2+20)
	out[0] = BLEAdvTypeSecureMfg1E
	out[1] = byte((7 << 5) | 20) // 0xF4
	copy(out[2:], dh)
	return out
}

// BLEDeviceHash computes the 20-byte RSA public key hash carried in Secure Adv (0x1F / 0x1E):
//
//	HMAC-SHA256(key = rsaPubDER[0:16], data = rsaPubDER)[0:20]
func BLEDeviceHash(rsaPubDER []byte) []byte {
	if len(rsaPubDER) < 16 {
		return nil
	}
	mac := hmac.New(sha256.New, rsaPubDER[:16])
	mac.Write(rsaPubDER)
	sum := mac.Sum(nil)
	return sum[:20]
}

// EncodeBLESecureAdv builds optional Secure Adv ManufacturerData (0x1F) and ServiceData (0x2F).
func EncodeBLESecureAdv(rsaPubDER []byte, summaryHex string) (secMfg []byte, secSvc []byte) {
	dh := BLEDeviceHash(rsaPubDER)
	if len(dh) == 20 {
		secMfg = make([]byte, 2+20)
		secMfg[0] = BLEAdvTypeSecureMfg
		secMfg[1] = byte((7 << 5) | 20) // 0xF4
		copy(secMfg[2:], dh)
	}
	sum6 := Summary6Bytes(summaryHex)
	var pref [8]byte
	copy(pref[:6], sum6[:])
	secSvc = make([]byte, 4+8+1)
	secSvc[0] = BLEAdvTypeSecureSvc
	secSvc[1] = 0x03
	secSvc[2] = 0x00
	secSvc[3] = 0x03
	copy(secSvc[4:12], pref[:])
	secSvc[12] = 0x1F
	return secMfg, secSvc
}

// DecodeBLEAdv parses ManufacturerData and DataSections from a received BLE packet.
// Returns (info, true) if the packet belongs to HONOR/HUAWEI Share (0x027D, 0x09C6, or 0xFE35).
func DecodeBLEAdv(mfgList []BLEMfg, sections []BLESection) (*BLEAdvInfo, bool) {
	var info BLEAdvInfo
	matched := false

	parseDiscoverInd := func(body []byte, company uint16) bool {
		if len(body) < 9 {
			return false
		}
		info.Flags = uint16(body[1])<<8 | uint16(body[2])
		info.NearbyVer = int(body[2] & 0x0F)
		copy(info.BusinessData[:], body[3:9])
		info.IsPublish = isSharePublish(info.BusinessData)
		info.IsShare = isShareBusinessData(info.BusinessData)
		info.DeviceType = inferBLEDeviceType(body[1])
		// Huawei phone uses 0x90xx (bit0=0); Huawei PC profile uses 0x52xx or 0x53F8.
		info.IsHuawei = (company == BLECompanyHuawei || company == 0) &&
			(((body[1] & 0x01) == 0) || (body[1] == 0x53 && (body[2]&0xF8) == 0xF8))
		parseCompactTLVs(body[9:], func(t byte, v []byte) {
			switch t {
			case 0:
				if len(v) == 6 {
					info.Summary = strings.ToUpper(hex.EncodeToString(v))
				}
			case 1:
				info.AccountHash = append([]byte(nil), v...)
			case 2:
				if utf8.Valid(v) && len(v) > 0 && info.DeviceName == "" {
					info.DeviceName = string(v)
				}
			case 3:
				if utf8.Valid(v) && len(v) > 0 {
					info.DeviceName = string(v)
				}
			case 4:
				info.AbilityData = append([]byte(nil), v...)
			}
		})
		return true
	}

	parseScanResp := func(body []byte) {
		parseCompactTLVs(body[1:], func(t byte, v []byte) {
			switch t {
			case 0:
				if len(v) == 6 && info.Summary == "" {
					info.Summary = strings.ToUpper(hex.EncodeToString(v))
				}
			case 2:
				if utf8.Valid(v) && len(v) > 0 && info.DeviceName == "" {
					info.DeviceName = string(v)
				}
			case 3:
				if utf8.Valid(v) && len(v) > 0 {
					info.DeviceName = string(v)
				}
			case 4:
				info.AbilityData = append([]byte(nil), v...)
			}
		})
	}

	for _, m := range mfgList {
		if m.Company != BLECompanyHuawei && m.Company != BLECompanyHonor {
			continue
		}
		if len(m.Data) < 2 {
			continue
		}
		info.CompanyID = m.Company
		switch m.Data[0] {
		case BLEAdvTypeDiscoverMfg:
			if parseDiscoverInd(m.Data, m.Company) {
				matched = true
			}
		case BLEAdvTypeDiscoverSvc:
			// Also accept 0x0F carried inside ManufacturerData.
			matched = true
			info.IsShare = true
			parseScanResp(m.Data)
		case BLEAdvTypeSecureMfg, BLEAdvTypeSecureMfg1E:
			matched = true
			parseCompactTLVs(m.Data[1:], func(t byte, v []byte) {
				if t == 7 && len(v) == 20 {
					info.DeviceHash = append([]byte(nil), v...)
				}
			})
		case 0x01:
			// Huawei SoftBus ScanResponse TLV: [0x01][len][UTF-8 device name]...
			nlen := int(m.Data[1])
			if nlen > 0 && 2+nlen <= len(m.Data) && utf8.Valid(m.Data[2:2+nlen]) {
				info.DeviceName = string(m.Data[2 : 2+nlen])
				matched = true
			}
		}
	}

	for _, s := range sections {
		if s.Type != 0x16 || len(s.Data) < 3 {
			continue
		}
		uuid := uint16(s.Data[0]) | uint16(s.Data[1])<<8
		if uuid != BLEServiceFE35 {
			continue
		}
		body := s.Data[2:]
		switch body[0] {
		case BLEAdvTypeDiscoverMfg:
			// Also accept 0x0E carried inside 0xFE35 ServiceData.
			if parseDiscoverInd(body, info.CompanyID) {
				matched = true
			}
		case BLEAdvTypeDiscoverSvc:
			matched = true
			info.IsShare = true
			parseScanResp(body)
		case BLEAdvTypeSecureMfg, BLEAdvTypeSecureMfg1E:
			matched = true
			parseCompactTLVs(body[1:], func(t byte, v []byte) {
				if t == 7 && len(v) == 20 {
					info.DeviceHash = append([]byte(nil), v...)
				}
			})
		case BLEAdvTypeSecureSvc:
			if len(body) >= 12 {
				matched = true
				info.DeviceIDPref = append([]byte(nil), body[4:12]...)
			}
		}
	}

	if !matched {
		return nil, false
	}
	return &info, true
}

func parseCompactTLVs(b []byte, fn func(t byte, v []byte)) {
	for i := 0; i < len(b); {
		hdr := b[i]
		i++
		t := hdr >> 5
		l := int(hdr & 0x1F)
		if i+l > len(b) {
			break
		}
		fn(t, b[i:i+l])
		i += l
	}
}

func isSharePublish(b [6]byte) bool {
	return b[3] == 0x01 && b[5]&0x01 != 0
}

func isShareBusinessData(b [6]byte) bool {
	// Subscribe [0:3] or Publish [3:6] has Share bit (01 00 01, or bit0 in byte2/byte5).
	sub := (b[0] == 0x01 && b[2]&0x01 != 0)
	return sub || isSharePublish(b)
}

func inferBLEDeviceType(flagsHi byte) int {
	// Observed live values:
	//   0x53 / 0x52 -> PC (high nibble 0x5)
	//   0x90 / 0x91 -> Phone (high nibble 0x9)
	//   0x80 / 0xA0 -> Tablet/Pad
	switch flagsHi >> 4 {
	case 0x5:
		return DevicePC
	case 0xA, 0xB:
		return DevicePad
	case 0x9:
		return DevicePhone
	default:
		return DevicePhone
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	return s[:n]
}
