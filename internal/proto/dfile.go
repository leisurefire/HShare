package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// HarmonyOS / HONOR / Huawei DFile UDP transport (UDP 63127).
//
// Outer header (8 bytes, big-endian):
//
//	byte 0    type   1=FILE_HEADER, 2=FILE_HEADER_CONFIRM, 4=FILE_DATA,
//	                 5=FILE_TRANSFER_DATA_ACK, 6=FILE_TRANSFER_DONE,
//	                 7=FILE_TRANSFER_DONE_ACK, 8=SETTING, 11=BACK_PRESSURE/RESPOND
//	byte 1    flags  for type=4 DATA:
//	                   0x00 = first block of a multi-block file
//	                   0x01 = continuation block
//	                   0x03 = last block of file (bit 1 = 0x02 END flag; also used on single-block files)
//	bytes 2-3        reserved (0)
//	bytes 4-5        transId / session id (captured: 0x0001)
//	bytes 6-7        payload length after the 8-byte header
//
// Inner payloads (all big-endian):
//
//	type 1 (FILE_HEADER):          u16 fileNum | fileNum * (u16 fileId | u64 fileSize | u16 nameLen | name)
//	type 2 (FILE_HEADER_CONFIRM):  fileNum * u16 fileId (captured single file: 0001)
//	type 4 (FILE_DATA):            u16 fileId | u32 seq | data (max 1458 bytes)
//	type 5 (DATA_ACK):             u16 recvFrameRate | u32 curRetryCount | N * (u16 fileId | u32 missingSeq)
//	                               (6 zero bytes when all blocks received, N=0)
//	type 6 (TRANSFER_DONE):        repeated u16 fileId (captured single file: 0001)
//	type 7 (TRANSFER_DONE_ACK):    empty payload (repeated 3x)
//	type 8 (SETTING):              u16 mtu (0x05c0=1472) | u16 connType (0x0001) | u32 cap (0x00000001) [+ optional ext]
//	type 11 (RESPOND):             16 bytes (PC: 0000011f 0000011f ffffffc6 00000000)

const (
	DFileUDPPort = 63127

	DFileTypeList    byte = 1  // FILE_HEADER
	DFileTypeAck     byte = 2  // FILE_HEADER_CONFIRM
	DFileTypeData    byte = 4  // FILE_DATA
	DFileTypeFlow5   byte = 5  // FILE_TRANSFER_DATA_ACK
	DFileTypeFlow6   byte = 6  // FILE_TRANSFER_DONE
	DFileTypeFinish  byte = 7  // FILE_TRANSFER_DONE_ACK
	DFileTypeHello   byte = 8  // SETTING
	DFileTypeRespond byte = 11 // BACK_PRESSURE / RESPOND

	DFileDataFlagFirst byte = 0x00
	DFileDataFlagMid   byte = 0x01
	DFileDataFlagEnd   byte = 0x02 // bitmask: last block of this file
	DFileDataFlagLast  byte = 0x03 // captured on both single-block and multi-block last packets

	DFileHeaderLen = 8
	DFileMaxUDP    = 1472
	DFileMaxData   = DFileMaxUDP - DFileHeaderLen - 6 // 1458 bytes of file payload per datagram

	// DFileDataAckHeaderLen is the 6-byte DataRetryFeedback prefix at the start
	// of every type-5 FILE_TRANSFER_DATA_ACK payload:
	//   u16 BE recvFrameRate | u32 BE curRetryCount
	// followed by N * 6-byte DataRetryUnit entries (u16 BE fileId | u32 BE seq).
	DFileDataAckHeaderLen = 6

	// DFileDefaultRecvFrameRate is the positive receive-rate hint advertised in
	// type-5 retransmission requests so the HarmonyOS sender does not throttle
	// down to 1 frame/interval during recovery.
	DFileDefaultRecvFrameRate uint16 = 200
)

// DFileFrame is a decoded DFile UDP datagram.
type DFileFrame struct {
	Type    byte
	Flags   byte
	Session uint16 // transId (1-based)
	Length  uint16 // payload length declared in the header
	Payload []byte // payload bytes following the 8-byte header
}

// DecodeDFileFrame parses a DFile outer header and validates the length.
func DecodeDFileFrame(b []byte) (*DFileFrame, error) {
	if len(b) < DFileHeaderLen {
		return nil, errors.New("dfile: short datagram")
	}
	f := &DFileFrame{
		Type:    b[0],
		Flags:   b[1],
		Session: binary.BigEndian.Uint16(b[4:6]),
		Length:  binary.BigEndian.Uint16(b[6:8]),
		Payload: append([]byte(nil), b[DFileHeaderLen:]...),
	}
	if int(f.Length) != len(f.Payload) {
		return nil, fmt.Errorf("dfile: length mismatch header=%d actual=%d", f.Length, len(f.Payload))
	}
	return f, nil
}

// Encode serialises the frame.
func (f *DFileFrame) Encode() []byte {
	out := make([]byte, DFileHeaderLen+len(f.Payload))
	out[0] = f.Type
	out[1] = f.Flags
	binary.BigEndian.PutUint16(out[4:6], f.Session)
	binary.BigEndian.PutUint16(out[6:8], uint16(len(f.Payload)))
	copy(out[DFileHeaderLen:], f.Payload)
	return out
}

// DFileFileInfo is one entry of a type-1 FILE_HEADER payload.
type DFileFileInfo struct {
	FileID uint16 // 1-based file id within this transId
	Size   uint64 // 64-bit file size in bytes
	Name   string
}

// DecodeDFileList parses a type-1 FILE_HEADER payload.
func DecodeDFileList(payload []byte) ([]DFileFileInfo, error) {
	if len(payload) < 2 {
		return nil, errors.New("dfile: short file list")
	}
	count := int(binary.BigEndian.Uint16(payload[0:2]))
	if count == 0 || count > 1024 {
		return nil, fmt.Errorf("dfile: bad file count %d", count)
	}
	off := 2
	out := make([]DFileFileInfo, 0, count)
	for i := 0; i < count; i++ {
		if off+12 > len(payload) {
			return nil, errors.New("dfile: truncated file entry")
		}
		info := DFileFileInfo{
			FileID: binary.BigEndian.Uint16(payload[off : off+2]),
			Size:   binary.BigEndian.Uint64(payload[off+2 : off+10]),
		}
		nameLen := int(binary.BigEndian.Uint16(payload[off+10 : off+12]))
		off += 12
		if nameLen <= 0 || off+nameLen > len(payload) {
			return nil, fmt.Errorf("dfile: bad name length %d", nameLen)
		}
		info.Name = string(payload[off : off+nameLen])
		off += nameLen
		out = append(out, info)
	}
	return out, nil
}

// EncodeDFileList builds a type-1 FILE_HEADER payload for a single file.
func EncodeDFileList(fileID uint16, info DFileFileInfo) []byte {
	if info.FileID == 0 {
		if fileID == 0 {
			fileID = 1
		}
		info.FileID = fileID
	}
	return EncodeDFileListMany([]DFileFileInfo{info})
}

// EncodeDFileListMany builds a type-1 FILE_HEADER payload for one or more files.
func EncodeDFileListMany(files []DFileFileInfo) []byte {
	out := make([]byte, 2, 2+len(files)*32)
	binary.BigEndian.PutUint16(out[0:2], uint16(len(files)))
	for i, info := range files {
		fid := info.FileID
		if fid == 0 {
			fid = uint16(i + 1)
		}
		name := []byte(info.Name)
		var hdr [12]byte
		binary.BigEndian.PutUint16(hdr[0:2], fid)
		binary.BigEndian.PutUint64(hdr[2:10], info.Size)
		binary.BigEndian.PutUint16(hdr[10:12], uint16(len(name)))
		out = append(out, hdr[:]...)
		out = append(out, name...)
	}
	return out
}

// EncodeDFileHeaderConfirm builds a type-2 FILE_HEADER_CONFIRM payload listing confirmed fileIds.
func EncodeDFileHeaderConfirm(fileIDs []uint16) []byte {
	out := make([]byte, len(fileIDs)*2)
	for i, id := range fileIDs {
		binary.BigEndian.PutUint16(out[i*2:i*2+2], id)
	}
	return out
}

// DFileDataHeader is the 6-byte inner header of a type-4 FILE_DATA segment.
type DFileDataHeader struct {
	FileID uint16 // 1-based file id
	Seq    uint32 // 0-based block sequence number
}

// DecodeDFileData splits a type-4 payload into its inner header and file bytes.
func DecodeDFileData(payload []byte) (DFileDataHeader, []byte, error) {
	var h DFileDataHeader
	if len(payload) < 6 {
		return h, nil, errors.New("dfile: short data segment")
	}
	h.FileID = binary.BigEndian.Uint16(payload[0:2])
	h.Seq = binary.BigEndian.Uint32(payload[2:6])
	return h, payload[6:], nil
}

// EncodeDFileData builds a type-4 FILE_DATA payload.
func EncodeDFileData(fileID uint16, seq uint32, data []byte) []byte {
	out := make([]byte, 6+len(data))
	binary.BigEndian.PutUint16(out[0:2], fileID)
	binary.BigEndian.PutUint32(out[2:6], seq)
	copy(out[6:], data)
	return out
}

// DFileMissingBlock identifies one missing block in a type-5 FILE_TRANSFER_DATA_ACK frame.
type DFileMissingBlock struct {
	FileID uint16
	Seq    uint32
}

// EncodeDFileDataAck encodes a type-5 FILE_TRANSFER_DATA_ACK payload:
// 6-byte DataRetryFeedback header (u16 recvFrameRate | u32 curRetryCount)
// followed by N * 6-byte DataRetryUnit entries (u16 fileId | u32 seq).
func EncodeDFileDataAck(recvFrameRate uint16, curRetryCount uint32, missing []DFileMissingBlock) []byte {
	out := make([]byte, DFileDataAckHeaderLen+len(missing)*6)
	binary.BigEndian.PutUint16(out[0:2], recvFrameRate)
	binary.BigEndian.PutUint32(out[2:6], curRetryCount)
	for i, m := range missing {
		off := DFileDataAckHeaderLen + i*6
		binary.BigEndian.PutUint16(out[off:off+2], m.FileID)
		binary.BigEndian.PutUint32(out[off+2:off+6], m.Seq)
	}
	return out
}

// EncodeDFileDataAckOK encodes the 6-byte all-received type-5 ACK payload (0000 00000000).
func EncodeDFileDataAckOK() []byte {
	return EncodeDFileDataAck(0, 0, nil)
}

// EncodeDFileDataAckMissing encodes a type-5 ACK requesting retransmission of missing blocks.
func EncodeDFileDataAckMissing(missing []DFileMissingBlock) []byte {
	if len(missing) == 0 {
		return EncodeDFileDataAckOK()
	}
	return EncodeDFileDataAck(DFileDefaultRecvFrameRate, uint32(len(missing)), missing)
}

// DecodeDFileDataAckMissing parses a type-5 FILE_TRANSFER_DATA_ACK payload,
// skipping the mandatory 6-byte DataRetryFeedback header.
// Returns an empty slice when all blocks were acknowledged (0000 00000000).
func DecodeDFileDataAckMissing(payload []byte) []DFileMissingBlock {
	if len(payload) < DFileDataAckHeaderLen {
		return nil
	}
	var out []DFileMissingBlock
	for off := DFileDataAckHeaderLen; off+6 <= len(payload); off += 6 {
		fid := binary.BigEndian.Uint16(payload[off : off+2])
		seq := binary.BigEndian.Uint32(payload[off+2 : off+6])
		if fid == 0 && seq == 0 {
			continue
		}
		out = append(out, DFileMissingBlock{FileID: fid, Seq: seq})
	}
	return out
}

// EncodeDFileTransferDone builds a type-6 FILE_TRANSFER_DONE payload listing finished fileIds.
func EncodeDFileTransferDone(fileIDs []uint16) []byte {
	return EncodeDFileHeaderConfirm(fileIDs)
}

// DecodeDFileTransferDone parses a type-6 FILE_TRANSFER_DONE payload.
func DecodeDFileTransferDone(payload []byte) []uint16 {
	n := len(payload) / 2
	out := make([]uint16, n)
	for i := 0; i < n; i++ {
		out[i] = binary.BigEndian.Uint16(payload[i*2 : i*2+2])
	}
	return out
}

// DecodeDFileHello reads the MTU from a type-8 SETTING payload (captured 0x05c0 = 1472).
func DecodeDFileHello(payload []byte) (mtu uint16, rest []byte, err error) {
	if len(payload) < 2 {
		return 0, nil, errors.New("dfile: short hello")
	}
	return binary.BigEndian.Uint16(payload[0:2]), append([]byte(nil), payload[2:]...), nil
}

// EncodeDFileSetting builds the 8-byte PC SETTING (type-8) payload
// (mtu | connType=0x0001 | capability=0x00000001).
func EncodeDFileSetting(mtu uint16) []byte {
	if mtu == 0 {
		mtu = DFileMaxUDP
	}
	return []byte{byte(mtu >> 8), byte(mtu), 0x00, 0x01, 0x00, 0x00, 0x00, 0x01}
}

// EncodeDFileRespond builds the 16-byte PC type-11 back-pressure/respond payload.
func EncodeDFileRespond() []byte {
	return []byte{
		0x00, 0x00, 0x01, 0x1f,
		0x00, 0x00, 0x01, 0x1f,
		0xff, 0xff, 0xff, 0xc6,
		0x00, 0x00, 0x00, 0x00,
	}
}
