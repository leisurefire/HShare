package proto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// DTCP LAN data-channel framing used for honshare <-> honshare transfers.
//
// Each frame carries a fixed 16-bit magic header (magic/version/type/flags/
// length/serial), a JSON metadata header, raw file chunks, and per-file ACKs.
// See docs/PROTOCOL.md for the wire specification.

const (
	DtcpMagic   uint16 = 0x4454 // "DT" little-endian
	DtcpVersion uint16 = 2
)

// DTCP frame types used by the sender/receiver state machines.
const (
	DtypeMeta   uint16 = 1 // JSON file list (MetaFrame)
	DtypeData   uint16 = 2 // raw file chunk
	DtypeAck    uint16 = 3 // per-file ack (Ack)
	DtypeFin    uint16 = 4 // all files sent
	DtypeDone   uint16 = 5 // receiver finished
	DtypeCancel uint16 = 6 // either side cancels
)

// Header is the DTCP frame header (Dtcp::DataTransProtocol::ReadHeader).
type Header struct {
	Magic   uint16
	Version uint16
	DType   uint16
	Flags   uint16
	Length  uint32 // payload length
	Serial  uint32 // frame serial
}

const DtcpHdrLen = 16

func (h Header) Encode() []byte {
	b := make([]byte, DtcpHdrLen)
	binary.LittleEndian.PutUint16(b[0:], h.Magic)
	binary.LittleEndian.PutUint16(b[2:], h.Version)
	binary.LittleEndian.PutUint16(b[4:], h.DType)
	binary.LittleEndian.PutUint16(b[6:], h.Flags)
	binary.LittleEndian.PutUint32(b[8:], h.Length)
	binary.LittleEndian.PutUint32(b[12:], h.Serial)
	return b
}

func DecodeHeader(b []byte) (Header, error) {
	var h Header
	if len(b) < DtcpHdrLen {
		return h, errors.New("dtcp: short header")
	}
	h.Magic = binary.LittleEndian.Uint16(b[0:])
	h.Version = binary.LittleEndian.Uint16(b[2:])
	h.DType = binary.LittleEndian.Uint16(b[4:])
	h.Flags = binary.LittleEndian.Uint16(b[6:])
	h.Length = binary.LittleEndian.Uint32(b[8:])
	h.Serial = binary.LittleEndian.Uint32(b[12:])
	if h.Magic != DtcpMagic {
		return h, fmt.Errorf("dtcp: bad magic 0x%04x", h.Magic)
	}
	if h.Length > 64*1024*1024 {
		return h, fmt.Errorf("dtcp: frame too large: %d", h.Length)
	}
	return h, nil
}

const MaxChunk = 256 * 1024

// FileMeta describes one file in a transfer list (metadata JSON keys use
// task_fileName, task_fileType, task_fileNum, task_fileSize, task_mtime, etc.).
type FileMeta struct {
	TaskID    string   `json:"task_taskId"`
	Summary   string   `json:"task_summary"`
	FileName  string   `json:"task_fileName"`
	FileType  string   `json:"task_fileType"`
	Size      int64    `json:"task_fileSize"`
	ModTime   int64    `json:"task_mtime,omitempty"` // optional peer mtime (Unix ms, used in honshare LAN protocol)
	FileNum   int      `json:"task_fileNum"`
	Entrance  int      `json:"task_entrance,omitempty"`
	Paths     []string `json:"task_filePaths,omitempty"`
	Thumbnail string   `json:"task_thumbnail,omitempty"`
	// Data carries inline content (used for text shares sent as a DFile
	// "1.txt"); it is never serialised into the LAN JSON metadata.
	Data []byte `json:"-"`
}

// TextMeta carries a clipboard/text share (Dtcp::SendText).
type TextMeta struct {
	TaskID  string `json:"task_taskId,omitempty"`
	Summary string `json:"task_summary,omitempty"`
	Text    string `json:"text"`
}

// MetaFrame is the DtypeMeta payload.
type MetaFrame struct {
	Version uint16     `json:"version"`
	TaskID  string     `json:"taskId,omitempty"`
	Kind    string     `json:"kind"` // "file" | "text"
	Summary string     `json:"summary"`
	Files   []FileMeta `json:"tasksinfo,omitempty"`
	Text    *TextMeta  `json:"text,omitempty"`
	Total   int64      `json:"totalSize"`
	Device  string     `json:"device,omitempty"` // sender nickname
	BtName  string     `json:"btname,omitempty"` // sender bluetooth name
	Time    int64      `json:"time,omitempty"`   // unix ms
}

// ReadFrame reads one full DTCP frame from r.
func ReadFrame(r io.Reader) (Header, []byte, error) {
	var hb [DtcpHdrLen]byte
	if _, err := io.ReadFull(r, hb[:]); err != nil {
		return Header{}, nil, err
	}
	h, err := DecodeHeader(hb[:])
	if err != nil {
		return Header{}, nil, err
	}
	buf := make([]byte, h.Length)
	if _, err := io.ReadFull(r, buf); err != nil {
		return Header{}, nil, err
	}
	return h, buf, nil
}

// WriteFrame writes a header+payload frame.
func WriteFrame(w io.Writer, dtype uint16, serial uint32, payload []byte) error {
	h := Header{Magic: DtcpMagic, Version: DtcpVersion, DType: dtype, Length: uint32(len(payload)), Serial: serial}
	if _, err := w.Write(h.Encode()); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// WriteJSONFrame marshals v as JSON and writes it as one frame.
func WriteJSONFrame(w io.Writer, dtype uint16, serial uint32, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, dtype, serial, b)
}

// Ack is the payload of a DtypeAck frame.
type Ack struct {
	Index int    `json:"index"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
}

// Sender streams files over a connected transport using DTCP framing.
type Sender struct {
	W          io.Writer
	R          io.Reader
	serial     uint32
	OnProgress func(index int, sent, total int64)
}

func (s *Sender) nextSerial() uint32 { s.serial++; return s.serial }

// SendFiles sends meta followed by each file's bytes. open(i) returns the
// content reader for Files[i]. The receiver acknowledges each file; the sender
// finishes with DtypeFin and waits for DtypeDone.
func (s *Sender) SendFiles(meta MetaFrame, open func(i int) (io.ReadCloser, error)) error {
	if meta.Total == 0 {
		for _, f := range meta.Files {
			meta.Total += f.Size
		}
	}
	if err := WriteJSONFrame(s.W, DtypeMeta, s.nextSerial(), meta); err != nil {
		return err
	}
	for i, f := range meta.Files {
		rc, err := open(i)
		if err != nil {
			return fmt.Errorf("open file %q: %w", f.FileName, err)
		}
		var sent int64
		buf := make([]byte, MaxChunk)
		for {
			n, rerr := rc.Read(buf)
			if n > 0 {
				if err := WriteFrame(s.W, DtypeData, s.nextSerial(), buf[:n]); err != nil {
					rc.Close()
					return err
				}
				sent += int64(n)
				if s.OnProgress != nil {
					s.OnProgress(i, sent, f.Size)
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				rc.Close()
				return rerr
			}
		}
		rc.Close()
		if sent != f.Size {
			return fmt.Errorf("file %q: size changed (%d != %d)", f.FileName, sent, f.Size)
		}
		if err := s.waitAck(i); err != nil {
			return err
		}
	}
	if err := WriteFrame(s.W, DtypeFin, s.nextSerial(), nil); err != nil {
		return err
	}
	for {
		h, _, err := ReadFrame(s.R)
		if err != nil {
			return fmt.Errorf("wait done: %w", err)
		}
		if h.DType == DtypeDone {
			return nil
		}
	}
}

func (s *Sender) waitAck(i int) error {
	for {
		h, payload, err := ReadFrame(s.R)
		if err != nil {
			return fmt.Errorf("wait ack file %d: %w", i, err)
		}
		switch h.DType {
		case DtypeAck:
			var a Ack
			if err := json.Unmarshal(payload, &a); err != nil {
				return err
			}
			if a.Index != i {
				continue
			}
			if !a.OK {
				return fmt.Errorf("receiver rejected file %d: %s", i, a.Error)
			}
			return nil
		case DtypeCancel:
			var a Ack
			_ = json.Unmarshal(payload, &a)
			return fmt.Errorf("receiver cancelled transfer: %s", a.Error)
		}
	}
}

// SendText sends a text share.
func (s *Sender) SendText(meta MetaFrame) error {
	meta.Kind = "text"
	if err := WriteJSONFrame(s.W, DtypeMeta, s.nextSerial(), meta); err != nil {
		return err
	}
	return WriteFrame(s.W, DtypeFin, s.nextSerial(), nil)
}

// Receiver reads DTCP frames from R, writes accepted files into DestDir.
//
// Flow: DtypeMeta -> Accept(meta) -> per-file DtypeData* then DtypeAck,
// DtypeFin -> DtypeDone.
type Receiver struct {
	R          io.Reader
	W          io.Writer
	DestDir    string
	Accept     func(meta MetaFrame) bool // optional; nil = accept everything
	OnFile     func(meta FileMeta, path string)
	OnText     func(text string)
	OnProgress func(index int, recv, total int64)
	serial     uint32
}

func (r *Receiver) nextSerial() uint32 { r.serial++; return r.serial }

// Receive processes one incoming transfer. It returns the metadata it handled.
func (r *Receiver) Receive() (MetaFrame, error) {
	var meta MetaFrame
	h, payload, err := ReadFrame(r.R)
	if err != nil {
		return meta, err
	}
	if h.DType != DtypeMeta {
		return meta, fmt.Errorf("dtcp: expected meta frame, got type %d", h.DType)
	}
	if err := json.Unmarshal(payload, &meta); err != nil {
		return meta, fmt.Errorf("dtcp: bad meta: %w", err)
	}
	if r.Accept != nil && !r.Accept(meta) {
		_ = WriteJSONFrame(r.W, DtypeCancel, r.nextSerial(), Ack{OK: false, Error: "rejected"})
		return meta, errors.New("transfer rejected")
	}
	if meta.Kind == "text" {
		if meta.Text != nil && r.OnText != nil {
			r.OnText(meta.Text.Text)
		}
		return meta, WriteFrame(r.W, DtypeDone, r.nextSerial(), nil)
	}
	if err := os.MkdirAll(r.DestDir, 0o755); err != nil {
		return meta, err
	}
	for i, f := range meta.Files {
		path, err := r.recvFile(i, f)
		if err != nil {
			_ = WriteJSONFrame(r.W, DtypeAck, r.nextSerial(), Ack{Index: i, OK: false, Error: err.Error()})
			return meta, err
		}
		if r.OnFile != nil {
			r.OnFile(f, path)
		}
		if err := WriteJSONFrame(r.W, DtypeAck, r.nextSerial(), Ack{Index: i, OK: true, Bytes: f.Size}); err != nil {
			return meta, err
		}
	}
	// Consume until DtypeFin.
	for {
		h, _, err := ReadFrame(r.R)
		if err != nil {
			return meta, err
		}
		if h.DType == DtypeFin {
			break
		}
		if h.DType == DtypeCancel {
			return meta, errors.New("sender cancelled")
		}
	}
	return meta, WriteFrame(r.W, DtypeDone, r.nextSerial(), nil)
}

func uniquePath(dir, name string) string {
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return p
	}
	ext := filepath.Ext(name)
	base := name[:len(name)-len(ext)]
	for n := 1; ; n++ {
		cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, n, ext))
		if _, err := os.Stat(cand); errors.Is(err, os.ErrNotExist) {
			return cand
		}
	}
}

func (r *Receiver) recvFile(index int, f FileMeta) (string, error) {
	if f.Size < 0 {
		return "", fmt.Errorf("invalid size for %q", f.FileName)
	}
	name := sanitizeName(f.FileName)
	// Never let a transfer escape DestDir.
	destDir := r.DestDir
	tmp := filepath.Join(destDir, "."+name+".part")
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	var recv int64
	defer func() {
		if out != nil {
			out.Close()
			os.Remove(tmp)
		}
	}()
	for recv < f.Size {
		h, payload, err := ReadFrame(r.R)
		if err != nil {
			return "", fmt.Errorf("recv file %d: %w", index, err)
		}
		switch h.DType {
		case DtypeData:
			if recv+int64(len(payload)) > f.Size {
				return "", fmt.Errorf("file %d: received more bytes than declared", index)
			}
			if _, err := out.Write(payload); err != nil {
				return "", err
			}
			recv += int64(len(payload))
			if r.OnProgress != nil {
				r.OnProgress(index, recv, f.Size)
			}
		case DtypeCancel:
			return "", errors.New("sender cancelled")
		}
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	if err := out.Close(); err != nil {
		out = nil
		return "", err
	}
	out = nil
	// Reject archive-path components are already flattened by sanitizeName.
	final := uniquePath(destDir, name)
	if err := os.Rename(tmp, final); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if f.ModTime > 0 {
		mt := time.UnixMilli(f.ModTime)
		_ = os.Chtimes(final, mt, mt)
	}
	return final, nil
}

func sanitizeName(name string) string {
	out := make([]rune, 0, len(name))
	for _, r := range name {
		if r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' || r < 0x20 {
			out = append(out, '_')
		} else {
			out = append(out, r)
		}
	}
	if len(out) == 0 || string(out) == "." || string(out) == ".." {
		return "unnamed"
	}
	return string(out)
}
