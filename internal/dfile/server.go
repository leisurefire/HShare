// Package dfile implements the HarmonyOS / HONOR / Huawei DFile UDP
// file-transfer session layer (UDP 63127).
package dfile

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"honshare/internal/proto"
)

// PacketConn is the subset of *net.UDPConn the server needs.
type PacketConn interface {
	ReadFrom(p []byte) (int, net.Addr, error)
	WriteTo(p []byte, addr net.Addr) (int, error)
}

// OnFile is called when a file has been fully reassembled.
type OnFile func(name string, data []byte) error

// Server is a DFile UDP receiver.
type Server struct {
	conn PacketConn
	// MaxFileSize guards against hostile sizes (default 4 GiB).
	MaxFileSize int64
	// RetryInterval controls how long Serve waits after the last received data
	// packet before sending a periodic type-5 FILE_TRANSFER_DATA_ACK retry list
	// for an incomplete session (default 120ms).
	RetryInterval time.Duration
	// OnLog optionally traces DFile control frames and errors.
	OnLog func(msg string)

	mu       sync.Mutex
	sessions map[uint16]*session
}

type fileState struct {
	info       proto.DFileFileInfo
	blocks     map[uint32][]byte
	totalBytes int64
	blockSize  int
	hasEnd     bool
	endSeq     uint32
	delivered  bool
}

func (fs *fileState) expectedEndSeq() (uint32, bool) {
	if fs.hasEnd {
		return fs.endSeq, true
	}
	if fs.info.Size == 0 {
		return 0, true
	}
	bs := fs.blockSize
	if bs <= 0 {
		bs = proto.DFileMaxData
	}
	return uint32((fs.info.Size - 1) / uint64(bs)), true
}

func (fs *fileState) complete() bool {
	if fs.delivered {
		return true
	}
	if fs.hasEnd {
		return uint32(len(fs.blocks)) == fs.endSeq+1
	}
	// Fallback when the sender's last block arrived via retransmit without
	// flag 0x02, or all expected blocks matching declared Size are present.
	if fs.info.Size > 0 && uint64(fs.totalBytes) == fs.info.Size {
		endSeq, ok := fs.expectedEndSeq()
		if ok && uint32(len(fs.blocks)) == endSeq+1 {
			for seq := uint32(0); seq <= endSeq; seq++ {
				if _, has := fs.blocks[seq]; !has {
					return false
				}
			}
			fs.hasEnd = true
			fs.endSeq = endSeq
			return true
		}
	}
	return false
}

func (fs *fileState) missing(limit int) []proto.DFileMissingBlock {
	if fs.delivered {
		return nil
	}
	endSeq, ok := fs.expectedEndSeq()
	if !ok {
		return nil
	}
	var out []proto.DFileMissingBlock
	for seq := uint32(0); seq <= endSeq; seq++ {
		if _, ok := fs.blocks[seq]; !ok {
			out = append(out, proto.DFileMissingBlock{FileID: fs.info.FileID, Seq: seq})
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (fs *fileState) assemble() []byte {
	out := make([]byte, 0, fs.totalBytes)
	for seq := uint32(0); seq <= fs.endSeq; seq++ {
		if blk, ok := fs.blocks[seq]; ok {
			out = append(out, blk...)
			delete(fs.blocks, seq)
		}
	}
	return out
}

type session struct {
	remote        net.Addr
	files         []*fileState
	byID          map[uint16]*fileState
	createdAt     time.Time
	lastDataAt    time.Time
	lastRetryAt   time.Time
	rxPackets     uint64
	headerReacked bool
	doneSent      bool
	doneSentAt    time.Time
	doneRetries   int
}

// missing collects missing blocks across files in sess that have actually
// started (or the first still-incomplete file in sequence order when maxFileID
// is 0), avoiding false retry requests for later files in a multi-file batch
// that the sender has not begun transmitting yet.
func (sess *session) missing(limit int, maxFileID uint16) []proto.DFileMissingBlock {
	var out []proto.DFileMissingBlock
	for i, fs := range sess.files {
		if fs.complete() {
			continue
		}
		if maxFileID > 0 && fs.info.FileID > maxFileID {
			break
		}
		// Only report blocks for a file that has received at least one block /
		// END marker, OR is the very first incomplete file (all earlier files
		// already completed, so its leading packets may have been lost).
		started := fs.hasEnd || len(fs.blocks) > 0
		if !started {
			allPriorDone := true
			for j := 0; j < i; j++ {
				if !sess.files[j].complete() {
					allPriorDone = false
					break
				}
			}
			if !allPriorDone {
				continue
			}
		}
		rem := 0
		if limit > 0 {
			rem = limit - len(out)
			if rem <= 0 {
				break
			}
		}
		out = append(out, fs.missing(rem)...)
	}
	return out
}

func (sess *session) fileIDs() []uint16 {
	ids := make([]uint16, len(sess.files))
	for i, fs := range sess.files {
		ids[i] = fs.info.FileID
	}
	return ids
}

func (sess *session) allComplete() bool {
	if len(sess.files) == 0 {
		return false
	}
	for _, fs := range sess.files {
		if !fs.complete() {
			return false
		}
	}
	return true
}

// NewServer wraps a UDP connection.
func NewServer(conn PacketConn) *Server {
	if uc, ok := conn.(*net.UDPConn); ok {
		// DFile is a bursty UDP stream: enlarge the receive buffer so a
		// multi-megabyte transfer is not dropped by the OS default (64 KB).
		_ = uc.SetReadBuffer(16 << 20)
	}
	return &Server{
		conn:          conn,
		MaxFileSize:   4 << 30,
		RetryInterval: 120 * time.Millisecond,
		sessions:      map[uint16]*session{},
	}
}

// Listen binds a UDP socket and starts serving in the background.
// onFile receives each reassembled file. The server stops when conn closes.
func Listen(addr string, onFile OnFile) (*net.UDPConn, *Server, error) {
	pc, err := net.ListenPacket("udp4", addr)
	if err != nil {
		return nil, nil, err
	}
	uc := pc.(*net.UDPConn)
	srv := NewServer(uc)
	go func() {
		defer uc.Close()
		_ = srv.Serve(onFile)
	}()
	return uc, srv, nil
}

// Serve loops reading datagrams until the connection is closed. It returns
// nil on a clean close.
func (s *Server) Serve(onFile OnFile) error {
	stopCh := make(chan struct{})
	defer close(stopCh)
	go s.retryLoop(stopCh)

	buf := make([]byte, 2048)
	for {
		n, addr, err := s.conn.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if n < proto.DFileHeaderLen {
			continue
		}
		if err := s.Handle(buf[:n], addr, onFile); err != nil {
			// Malformed datagrams (e.g. 1024-byte zero wakeup packets) are ignored.
			if s.OnLog != nil && buf[0] != 0 {
				s.OnLog(fmt.Sprintf("dfile RX err from %v (len=%d b0=%02x): %v", addr, n, buf[0], err))
			}
			continue
		}
	}
}

func (s *Server) retryInterval() time.Duration {
	if s.RetryInterval > 0 {
		return s.RetryInterval
	}
	return 120 * time.Millisecond
}

func (s *Server) retryLoop(stopCh <-chan struct{}) {
	interval := s.retryInterval()
	tickDur := interval / 2
	if tickDur < 20*time.Millisecond {
		tickDur = 20 * time.Millisecond
	}
	if tickDur > 60*time.Millisecond {
		tickDur = 60 * time.Millisecond
	}
	t := time.NewTicker(tickDur)
	defer t.Stop()
	for {
		select {
		case <-stopCh:
			return
		case now := <-t.C:
			s.tickRetries(now)
		}
	}
}

func (s *Server) tickRetries(now time.Time) {
	interval := s.retryInterval()
	s.mu.Lock()
	defer s.mu.Unlock()
	for sessID, sess := range s.sessions {
		if sess.remote == nil {
			continue
		}
		if sess.doneSent {
			if sess.doneRetries < 5 && now.Sub(sess.doneSentAt) >= 350*time.Millisecond {
				s.sendDoneFrames(sessID, sess, sess.remote)
				sess.doneSentAt = now
				sess.doneRetries++
			} else if now.Sub(sess.doneSentAt) > 15*time.Second {
				delete(s.sessions, sessID)
			}
			continue
		}
		if now.Sub(sess.lastDataAt) > 30*time.Second {
			delete(s.sessions, sessID)
			continue
		}
		// If FileList arrived but zero Data packets have arrived after 300ms,
		// re-send FILE_HEADER_CONFIRM once in case type-2 was lost.
		if sess.rxPackets == 0 {
			if !sess.headerReacked && now.Sub(sess.createdAt) >= 300*time.Millisecond {
				ack := proto.DFileFrame{
					Type:    proto.DFileTypeAck,
					Session: sessID,
					Payload: proto.EncodeDFileHeaderConfirm(sess.fileIDs()),
				}
				_, _ = s.conn.WriteTo(ack.Encode(), sess.remote)
				sess.headerReacked = true
			}
			continue
		}
		if now.Sub(sess.lastDataAt) >= interval && now.Sub(sess.lastRetryAt) >= interval {
			s.sendMissingAcksLocked(sessID, sess, sess.remote, now, "timer", 0)
		}
	}
}

const dfileMaxRetryPerDatagram = 200 // 8 + 6 + 200*6 = 1214 <= 1472 MTU

func (s *Server) sendMissingAcksLocked(sessID uint16, sess *session, addr net.Addr, now time.Time, reason string, maxFileID uint16) {
	missing := sess.missing(dfileMaxRetryPerDatagram*2, maxFileID)
	if len(missing) == 0 {
		return
	}
	sess.lastRetryAt = now
	for off := 0; off < len(missing); off += dfileMaxRetryPerDatagram {
		end := off + dfileMaxRetryPerDatagram
		if end > len(missing) {
			end = len(missing)
		}
		chunk := missing[off:end]
		ack5 := proto.DFileFrame{
			Type:    proto.DFileTypeFlow5,
			Session: sessID,
			Payload: proto.EncodeDFileDataAckMissing(chunk),
		}
		_, _ = s.conn.WriteTo(ack5.Encode(), addr)
	}
	if s.OnLog != nil {
		s.OnLog(fmt.Sprintf("dfile TX DataAck(5) [%s] sess=%d missing=%d first={fid=%d seq=%d}",
			reason, sessID, len(missing), missing[0].FileID, missing[0].Seq))
	}
}

// Reset drops all active/incomplete receive sessions immediately (e.g. when the
// outer DTCP control session cancels or closes), stopping periodic retry timers
// and releasing any buffered blocks.
func (s *Server) Reset() {
	s.mu.Lock()
	s.sessions = map[uint16]*session{}
	s.mu.Unlock()
}

// Handle processes one datagram (exported for tests/replay).
func (s *Server) Handle(b []byte, addr net.Addr, onFile OnFile) error {
	f, err := proto.DecodeDFileFrame(b)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	switch f.Type {
	case proto.DFileTypeHello:
		mtu := uint16(proto.DFileMaxUDP)
		if m, _, e := proto.DecodeDFileHello(f.Payload); e == nil && m > 0 {
			mtu = m
		}
		if s.OnLog != nil {
			s.OnLog(fmt.Sprintf("dfile RX Hello(8) from %v sess=%d mtu=%d len=%d", addr, f.Session, mtu, len(f.Payload)))
		}
		// Reply with exact captured PC type-11 response and 8-byte type-8 SETTING.
		resp := proto.DFileFrame{Type: proto.DFileTypeRespond, Payload: proto.EncodeDFileRespond()}
		_, _ = s.conn.WriteTo(resp.Encode(), addr)
		hello := proto.DFileFrame{Type: proto.DFileTypeHello, Payload: proto.EncodeDFileSetting(mtu)}
		_, _ = s.conn.WriteTo(hello.Encode(), addr)
		return nil

	case proto.DFileTypeList:
		list, err := proto.DecodeDFileList(f.Payload)
		if err != nil {
			return err
		}
		if s.OnLog != nil {
			s.OnLog(fmt.Sprintf("dfile RX FileList(1) from %v sess=%d count=%d first=%+v", addr, f.Session, len(list), list[0]))
		}
		// If this is a retransmitted FILE_HEADER from the exact same peer ip:port
		// for an already-active (in-progress) session with matching file list,
		// just re-send FILE_HEADER_CONFIRM. A new peer ip:port always starts fresh.
		if existing := s.sessions[f.Session]; existing != nil && !existing.doneSent &&
			existing.remote != nil && addr != nil && existing.remote.String() == addr.String() &&
			len(existing.files) == len(list) {
			same := true
			for i, info := range list {
				if existing.files[i].info != info {
					same = false
					break
				}
			}
			if same {
				ack := proto.DFileFrame{
					Type:    proto.DFileTypeAck,
					Session: f.Session,
					Payload: proto.EncodeDFileHeaderConfirm(existing.fileIDs()),
				}
				_, _ = s.conn.WriteTo(ack.Encode(), addr)
				return nil
			}
		}
		now := time.Now()
		sess := &session{
			remote:     addr,
			files:      make([]*fileState, 0, len(list)),
			byID:       make(map[uint16]*fileState, len(list)),
			createdAt:  now,
			lastDataAt: now,
		}
		for i, info := range list {
			if int64(info.Size) > s.MaxFileSize {
				return fmt.Errorf("dfile: file %q exceeds MaxFileSize", info.Name)
			}
			if info.FileID == 0 {
				info.FileID = uint16(i + 1)
			}
			fs := &fileState{
				info:      info,
				blocks:    make(map[uint32][]byte),
				blockSize: proto.DFileMaxData,
			}
			sess.files = append(sess.files, fs)
			sess.byID[info.FileID] = fs
		}
		s.sessions[f.Session] = sess
		ack := proto.DFileFrame{
			Type:    proto.DFileTypeAck,
			Session: f.Session,
			Payload: proto.EncodeDFileHeaderConfirm(sess.fileIDs()),
		}
		_, _ = s.conn.WriteTo(ack.Encode(), addr)
		return nil

	case proto.DFileTypeData:
		sess := s.sessions[f.Session]
		if sess == nil {
			return fmt.Errorf("dfile: data for unknown session %d", f.Session)
		}
		h, data, err := proto.DecodeDFileData(f.Payload)
		if err != nil {
			return err
		}
		fs := sess.byID[h.FileID]
		if fs == nil && len(sess.files) == 1 {
			fs = sess.files[0]
		}
		if fs == nil {
			return fmt.Errorf("dfile: unknown fileId %d in session %d", h.FileID, f.Session)
		}
		now := time.Now()
		sess.remote = addr
		sess.lastDataAt = now
		sess.rxPackets++
		if fs.delivered {
			// Retransmitted packet for an already-delivered file: throttle
			// re-acks so a burst of in-flight duplicates doesn't flood Done(5+6).
			if sess.allComplete() && now.Sub(sess.doneSentAt) >= 200*time.Millisecond {
				s.sendDoneFrames(f.Session, sess, addr)
				sess.doneSentAt = now
			}
			return nil
		}
		isEnd := (f.Flags & proto.DFileDataFlagEnd) != 0
		if !isEnd && len(data) > 0 {
			fs.blockSize = len(data)
		}
		if _, dup := fs.blocks[h.Seq]; !dup {
			if fs.totalBytes+int64(len(data)) > s.MaxFileSize {
				return errors.New("dfile: file exceeds MaxFileSize")
			}
			fs.blocks[h.Seq] = append([]byte(nil), data...)
			fs.totalBytes += int64(len(data))
		}
		if isEnd || (fs.info.Size == 0 && h.Seq == 0) {
			if !fs.hasEnd || h.Seq > fs.endSeq {
				fs.hasEnd = true
				fs.endSeq = h.Seq
			}
			if s.OnLog != nil {
				s.OnLog(fmt.Sprintf("dfile RX Data END sess=%d fid=%d seq=%d flags=%02x gotBlocks=%d totalBytes=%d/%d",
					f.Session, h.FileID, h.Seq, f.Flags, len(fs.blocks), fs.totalBytes, fs.info.Size))
			}
		}

		// Deliver each completed file immediately (frees block RAM during multi-file
		// batches and reports per-file progress).
		if fs.complete() {
			if err := s.deliverCompleted(sess, onFile); err != nil {
				return err
			}
		}
		// Once every file in the session is complete, emit type-5 OK + type-6 DONE.
		if sess.allComplete() {
			s.sendDoneFrames(f.Session, sess, addr)
			sess.doneSent = true
			sess.doneSentAt = now
			return nil
		}
		if isEnd && !fs.complete() && now.Sub(sess.lastRetryAt) >= 40*time.Millisecond {
			// Request retransmission of missing blocks up to this file immediately on END.
			s.sendMissingAcksLocked(f.Session, sess, addr, now, "end", fs.info.FileID)
		}
		return nil

	case proto.DFileTypeFlow5, proto.DFileTypeFlow6:
		reply := proto.DFileFrame{Type: f.Type, Session: f.Session, Payload: f.Payload}
		_, _ = s.conn.WriteTo(reply.Encode(), addr)
		return nil

	case proto.DFileTypeFinish:
		if s.OnLog != nil {
			s.OnLog(fmt.Sprintf("dfile RX Finish(7) sess=%d from=%v", f.Session, addr))
		}
		sess := s.sessions[f.Session]
		if sess != nil {
			if err := s.deliverCompleted(sess, onFile); err != nil {
				return err
			}
			delete(s.sessions, f.Session)
		}
		return nil
	}
	return nil
}

func (s *Server) sendDoneFrames(sessID uint16, sess *session, addr net.Addr) {
	ack5 := proto.DFileFrame{
		Type:    proto.DFileTypeFlow5,
		Session: sessID,
		Payload: proto.EncodeDFileDataAckOK(),
	}
	_, _ = s.conn.WriteTo(ack5.Encode(), addr)

	done6 := proto.DFileFrame{
		Type:    proto.DFileTypeFlow6,
		Session: sessID,
		Payload: proto.EncodeDFileTransferDone(sess.fileIDs()),
	}
	_, _ = s.conn.WriteTo(done6.Encode(), addr)
	if s.OnLog != nil {
		s.OnLog(fmt.Sprintf("dfile TX Done(5+6) sess=%d files=%d to=%v", sessID, len(sess.files), addr))
	}
}

func (s *Server) deliverCompleted(sess *session, onFile OnFile) error {
	for _, fs := range sess.files {
		if fs.delivered {
			continue
		}
		if !fs.complete() {
			// Fallback: if size matches totalBytes and blocks are contiguous from 0,
			// allow delivery on Finish even if a legacy sender omitted flag 0x02.
			if uint64(fs.totalBytes) == fs.info.Size && len(fs.blocks) > 0 {
				maxSeq := uint32(len(fs.blocks) - 1)
				ok := true
				for seq := uint32(0); seq <= maxSeq; seq++ {
					if _, has := fs.blocks[seq]; !has {
						ok = false
						break
					}
				}
				if ok {
					fs.hasEnd = true
					fs.endSeq = maxSeq
				}
			}
		}
		if !fs.complete() {
			continue
		}
		data := fs.assemble()
		fs.delivered = true
		fs.blocks = nil // free memory
		if onFile != nil {
			if err := onFile(fs.info.Name, data); err != nil {
				return err
			}
		}
	}
	return nil
}

// SaveFile is a convenience OnFile handler that writes into dir with a
// sanitized, Windows-safe, extension-preserving unique name.
func SaveFile(dir string) OnFile {
	return func(name string, data []byte) error {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		clean := sanitizeFilename(name)
		dst := filepath.Join(dir, clean)
		if _, err := os.Stat(dst); err == nil {
			ext := filepath.Ext(clean)
			base := strings.TrimSuffix(clean, ext)
			found := false
			for i := 1; i < 10000; i++ {
				cand := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
				if _, serr := os.Stat(cand); os.IsNotExist(serr) {
					dst = cand
					found = true
					break
				}
			}
			if !found {
				dst = filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, time.Now().UnixNano(), ext))
			}
		}
		return os.WriteFile(dst, data, 0o644)
	}
}

func sanitizeFilename(name string) string {
	// Strip any path separators (both '/' and '\').
	name = strings.ReplaceAll(name, "\\", "/")
	clean := filepath.Base(name)
	var sb strings.Builder
	sb.Grow(len(clean))
	for _, r := range clean {
		switch {
		case r < 0x20:
			continue
		case r == '<' || r == '>' || r == ':' || r == '"' || r == '/' || r == '\\' || r == '|' || r == '?' || r == '*':
			sb.WriteByte('_')
		default:
			sb.WriteRune(r)
		}
	}
	res := strings.TrimRight(strings.TrimSpace(sb.String()), ". ")
	if res == "" || res == "." || res == ".." {
		return "unnamed"
	}
	return res
}
