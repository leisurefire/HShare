package proto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// DTCP:Data preview channel wire format (big-endian binary stream).
const (
	DTCPShareInfoTypeFile uint32 = 6

	DTCPPreviewTypeMedia uint32 = 1 // MediaPreviewInfo (thumbnails + media-type TLV counts)
	DTCPPreviewTypeFile  uint32 = 2 // FilePreviewInfo (file count)

	// MediaPreviewInfo ext TLV tags: [byte tag][uint32 len=4][uint32 val]
	DTCPMediaTagImageNum byte = 1
	DTCPMediaTagVideoNum byte = 2
	DTCPMediaTagApkNum   byte = 3

	dtcpMaxBlobLen = 32 << 20 // 32 MiB guard for thumbnails / header image
)

// DTCPPreviewFile describes one file in a DTCP:Data preview packet.
type DTCPPreviewFile struct {
	FileName    string
	RelPath     string
	DisplayName string
	Size        uint64
	MimeType    string // e.g. "image/*", "video/*", "notMedia"
}

// DTCPPreview is the complete metadata packet sent by the file sender over
// the DTCP:Data TCP stream before previewOK / confirm on DTCP:Cmd.
type DTCPPreview struct {
	SessionID      string // exact session string, e.g. "-941712667"
	TotalSize      uint64
	ShareInfoType  uint32 // 6
	PreviewType    uint32 // 1 = MediaPreviewInfo, 2 = FilePreviewInfo
	SenderName     string
	InfoLabel      string // "FileInfo"
	Content        string // "{content:content}"
	Source         string // "source"
	PreviewName    string // first file name
	PreviewSize    uint64 // total size (repeated)
	TotalFileCount uint32 // used when PreviewType == DTCPPreviewFile

	// MediaPreviewInfo fields (used when PreviewType == DTCPPreviewMedia):
	Thumbnails [][]byte
	ImageNum   uint32
	VideoNum   uint32
	ApkNum     uint32
	RawExtTLV  []byte // preserved when reading unknown TLVs

	Files []DTCPPreviewFile
}

// NewFilePreview builds a standard FilePreviewInfo (PreviewType=2) packet.
func NewFilePreview(sessionID, senderName string, files []DTCPPreviewFile) *DTCPPreview {
	if sessionID != "" && !strings.HasPrefix(sessionID, "-") {
		sessionID = "-" + sessionID
	}
	var total uint64
	outFiles := make([]DTCPPreviewFile, len(files))
	for i, f := range files {
		if f.DisplayName == "" {
			f.DisplayName = f.FileName
		}
		if f.MimeType == "" {
			f.MimeType = DTCPMimeTypeForName(f.FileName)
		}
		total += f.Size
		outFiles[i] = f
	}
	firstName := ""
	if len(outFiles) > 0 {
		firstName = outFiles[0].FileName
	}
	return &DTCPPreview{
		SessionID:      sessionID,
		TotalSize:      total,
		ShareInfoType:  DTCPShareInfoTypeFile,
		PreviewType:    DTCPPreviewTypeFile,
		SenderName:     senderName,
		InfoLabel:      "FileInfo",
		Content:        "{content:content}",
		Source:         "source",
		PreviewName:    firstName,
		PreviewSize:    total,
		TotalFileCount: uint32(len(outFiles)),
		Files:          outFiles,
	}
}

// DTCPMimeTypeForName returns the Huawei/HONOR DTCP mime tag for a file name.
func DTCPMimeTypeForName(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".bmp", ".webp", ".heic":
		return "image/*"
	case ".mp4", ".mov", ".avi", ".mkv", ".3gp", ".webm":
		return "video/*"
	default:
		return "notMedia"
	}
}

// Encode serialises the DTCPPreview packet to bytes.
func (p *DTCPPreview) Encode() ([]byte, error) {
	var buf bytes.Buffer
	if err := WriteDTCPPreview(&buf, p); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteDTCPPreview writes a DTCPPreview packet to w.
func WriteDTCPPreview(w io.Writer, p *DTCPPreview) error {
	var buf bytes.Buffer
	writeStr16 := func(s string) error {
		b := []byte(s)
		if len(b) > 0xFFFF {
			return fmt.Errorf("dtcpdata: string too long (%d)", len(b))
		}
		var hdr [2]byte
		binary.BigEndian.PutUint16(hdr[:], uint16(len(b)))
		buf.Write(hdr[:])
		buf.Write(b)
		return nil
	}
	writeU32 := func(v uint32) {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], v)
		buf.Write(b[:])
	}
	writeU64 := func(v uint64) {
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], v)
		buf.Write(b[:])
	}

	shareInfoType := p.ShareInfoType
	if shareInfoType == 0 {
		shareInfoType = DTCPShareInfoTypeFile
	}
	previewType := p.PreviewType
	if previewType == 0 {
		previewType = DTCPPreviewTypeFile
	}
	infoLabel := p.InfoLabel
	if infoLabel == "" {
		infoLabel = "FileInfo"
	}
	content := p.Content
	if content == "" {
		content = "{content:content}"
	}
	source := p.Source
	if source == "" {
		source = "source"
	}
	previewSize := p.PreviewSize
	if previewSize == 0 {
		previewSize = p.TotalSize
	}
	previewName := p.PreviewName
	if previewName == "" && len(p.Files) > 0 {
		previewName = p.Files[0].FileName
	}

	if err := writeStr16(p.SessionID); err != nil {
		return err
	}
	writeU64(p.TotalSize)
	writeU32(shareInfoType)
	writeU32(previewType)
	if err := writeStr16(p.SenderName); err != nil {
		return err
	}
	if err := writeStr16(infoLabel); err != nil {
		return err
	}
	if err := writeStr16(content); err != nil {
		return err
	}
	if err := writeStr16(source); err != nil {
		return err
	}
	if err := writeStr16(previewName); err != nil {
		return err
	}
	writeU64(previewSize)

	switch previewType {
	case DTCPPreviewTypeFile:
		cnt := p.TotalFileCount
		if cnt == 0 {
			cnt = uint32(len(p.Files))
		}
		writeU32(cnt)
	case DTCPPreviewTypeMedia:
		writeU32(uint32(len(p.Thumbnails)))
		for _, th := range p.Thumbnails {
			writeU32(uint32(len(th)))
			buf.Write(th)
		}
		ext := p.RawExtTLV
		if len(ext) == 0 {
			ext = encodeMediaExtTLV(p.ImageNum, p.VideoNum, p.ApkNum)
		}
		writeU32(uint32(len(ext)))
		buf.Write(ext)
	default:
		return fmt.Errorf("dtcpdata: unsupported previewType %d", previewType)
	}

	writeU32(uint32(len(p.Files)))
	for _, f := range p.Files {
		disp := f.DisplayName
		if disp == "" {
			disp = f.FileName
		}
		mime := f.MimeType
		if mime == "" {
			mime = DTCPMimeTypeForName(f.FileName)
		}
		if err := writeStr16(f.FileName); err != nil {
			return err
		}
		if err := writeStr16(f.RelPath); err != nil {
			return err
		}
		if err := writeStr16(disp); err != nil {
			return err
		}
		writeU64(f.Size)
		if err := writeStr16(mime); err != nil {
			return err
		}
	}

	_, err := w.Write(buf.Bytes())
	return err
}

func encodeMediaExtTLV(imageNum, videoNum, apkNum uint32) []byte {
	out := make([]byte, 0, 27)
	appendTag := func(tag byte, val uint32) {
		var b [9]byte
		b[0] = tag
		binary.BigEndian.PutUint32(b[1:5], 4)
		binary.BigEndian.PutUint32(b[5:9], val)
		out = append(out, b[:]...)
	}
	appendTag(DTCPMediaTagImageNum, imageNum)
	appendTag(DTCPMediaTagVideoNum, videoNum)
	appendTag(DTCPMediaTagApkNum, apkNum)
	return out
}

// ReadDTCPPreview reads one DTCPPreview packet from r.
func ReadDTCPPreview(r io.Reader) (*DTCPPreview, error) {
	readStr16 := func() (string, error) {
		var hdr [2]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return "", err
		}
		n := int(binary.BigEndian.Uint16(hdr[:]))
		if n == 0 {
			return "", nil
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return "", err
		}
		return string(b), nil
	}
	readU32 := func() (uint32, error) {
		var b [4]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, err
		}
		return binary.BigEndian.Uint32(b[:]), nil
	}
	readU64 := func() (uint64, error) {
		var b [8]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, err
		}
		return binary.BigEndian.Uint64(b[:]), nil
	}
	readBlob := func() ([]byte, error) {
		n, err := readU32()
		if err != nil {
			return nil, err
		}
		if n > dtcpMaxBlobLen {
			return nil, fmt.Errorf("dtcpdata: blob too large (%d)", n)
		}
		if n == 0 {
			return nil, nil
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		return b, nil
	}

	p := &DTCPPreview{}
	var err error
	if p.SessionID, err = readStr16(); err != nil {
		return nil, fmt.Errorf("dtcpdata sessionID: %w", err)
	}
	if p.TotalSize, err = readU64(); err != nil {
		return nil, fmt.Errorf("dtcpdata totalSize: %w", err)
	}
	if p.ShareInfoType, err = readU32(); err != nil {
		return nil, fmt.Errorf("dtcpdata shareInfoType: %w", err)
	}
	if p.PreviewType, err = readU32(); err != nil {
		return nil, fmt.Errorf("dtcpdata previewType: %w", err)
	}
	if p.SenderName, err = readStr16(); err != nil {
		return nil, fmt.Errorf("dtcpdata senderName: %w", err)
	}
	if p.InfoLabel, err = readStr16(); err != nil {
		return nil, fmt.Errorf("dtcpdata infoLabel: %w", err)
	}
	if p.Content, err = readStr16(); err != nil {
		return nil, fmt.Errorf("dtcpdata content: %w", err)
	}
	if p.Source, err = readStr16(); err != nil {
		return nil, fmt.Errorf("dtcpdata source: %w", err)
	}
	if p.PreviewName, err = readStr16(); err != nil {
		return nil, fmt.Errorf("dtcpdata previewName: %w", err)
	}
	if p.PreviewSize, err = readU64(); err != nil {
		return nil, fmt.Errorf("dtcpdata previewSize: %w", err)
	}

	switch p.PreviewType {
	case DTCPPreviewTypeFile:
		if p.TotalFileCount, err = readU32(); err != nil {
			return nil, fmt.Errorf("dtcpdata totalFileCount: %w", err)
		}
	case DTCPPreviewTypeMedia:
		thumbCnt, err := readU32()
		if err != nil {
			return nil, fmt.Errorf("dtcpdata thumbCount: %w", err)
		}
		if thumbCnt > 64 {
			return nil, fmt.Errorf("dtcpdata too many thumbnails (%d)", thumbCnt)
		}
		p.Thumbnails = make([][]byte, 0, thumbCnt)
		for i := uint32(0); i < thumbCnt; i++ {
			th, err := readBlob()
			if err != nil {
				return nil, fmt.Errorf("dtcpdata thumb[%d]: %w", i, err)
			}
			p.Thumbnails = append(p.Thumbnails, th)
		}
		ext, err := readBlob()
		if err != nil {
			return nil, fmt.Errorf("dtcpdata extTLV: %w", err)
		}
		p.RawExtTLV = ext
		parseMediaExtTLV(ext, p)
	default:
		return nil, fmt.Errorf("dtcpdata: unknown previewType %d", p.PreviewType)
	}

	fileCount, err := readU32()
	if err != nil {
		return nil, fmt.Errorf("dtcpdata fileCount: %w", err)
	}
	if fileCount > 10000 {
		return nil, fmt.Errorf("dtcpdata too many files (%d)", fileCount)
	}
	p.Files = make([]DTCPPreviewFile, 0, fileCount)
	for i := uint32(0); i < fileCount; i++ {
		var f DTCPPreviewFile
		if f.FileName, err = readStr16(); err != nil {
			return nil, fmt.Errorf("dtcpdata file[%d].name: %w", i, err)
		}
		if f.RelPath, err = readStr16(); err != nil {
			return nil, fmt.Errorf("dtcpdata file[%d].relPath: %w", i, err)
		}
		if f.DisplayName, err = readStr16(); err != nil {
			return nil, fmt.Errorf("dtcpdata file[%d].displayName: %w", i, err)
		}
		if f.Size, err = readU64(); err != nil {
			return nil, fmt.Errorf("dtcpdata file[%d].size: %w", i, err)
		}
		if f.MimeType, err = readStr16(); err != nil {
			return nil, fmt.Errorf("dtcpdata file[%d].mime: %w", i, err)
		}
		p.Files = append(p.Files, f)
	}
	return p, nil
}

func parseMediaExtTLV(ext []byte, p *DTCPPreview) {
	off := 0
	for off+5 <= len(ext) {
		tag := ext[off]
		l := int(binary.BigEndian.Uint32(ext[off+1 : off+5]))
		off += 5
		if l < 0 || off+l > len(ext) {
			break
		}
		if l == 4 {
			val := binary.BigEndian.Uint32(ext[off : off+4])
			switch tag {
			case DTCPMediaTagImageNum:
				p.ImageNum = val
			case DTCPMediaTagVideoNum:
				p.VideoNum = val
			case DTCPMediaTagApkNum:
				p.ApkNum = val
			}
		}
		off += l
	}
}

// WriteDTCPHeaderImage writes the receiver's optional avatar/header image on
// DTCP:Data ([uint32 len][bytes]). Pass nil/empty for no avatar (writes 0x00000000).
func WriteDTCPHeaderImage(w io.Writer, img []byte) error {
	if len(img) > dtcpMaxBlobLen {
		return errors.New("dtcpdata: header image too large")
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(img)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(img) > 0 {
		_, err := w.Write(img)
		return err
	}
	return nil
}

// ReadDTCPHeaderImage reads the receiver's optional avatar/header image from DTCP:Data.
func ReadDTCPHeaderImage(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n > dtcpMaxBlobLen {
		return nil, fmt.Errorf("dtcpdata: header image too large (%d)", n)
	}
	if n == 0 {
		return nil, nil
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}
