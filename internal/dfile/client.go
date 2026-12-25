package dfile

import (
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"honshare/internal/proto"
)

// Client is the DFile UDP sender. Sequence:
//
//	send type 8  SETTING (8 bytes: 05c0 0001 00000001)
//	wait type 11 RESPOND + type 8 SETTING
//	send type 1  FILE_HEADER (u16 fileNum + entries of u16 fileId | u64 size | u16 nameLen | name)
//	wait type 2  FILE_HEADER_CONFIRM
//	send type 4  FILE_DATA (flags: 0x00 first of multi, 0x01 mid, 0x03 last/single)
//	wait type 5  DATA_ACK (retransmit missing blocks if requested) & type 6 TRANSFER_DONE
//	send type 7  TRANSFER_DONE_ACK (3x)
type Client struct {
	conn       net.Conn // connected UDP socket to the receiver's DFile port
	session    uint16
	OnProgress func(sent, total int64)
}

// NewClient dials addr (udp) under the given session (transId).
func NewClient(addr string, session uint16) (*Client, error) {
	return NewClientFrom(addr, session, nil)
}

// NewClientFrom keeps data on the interface used by the control connection.
func NewClientFrom(addr string, session uint16, local net.IP) (*Client, error) {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	if local != nil {
		dialer.LocalAddr = &net.UDPAddr{IP: local}
	}
	c, err := dialer.Dial("udp", addr)
	if err != nil {
		return nil, err
	}
	if uc, ok := c.(*net.UDPConn); ok {
		_ = uc.SetWriteBuffer(4 << 20)
		_ = uc.SetReadBuffer(2 << 20)
	}
	if session == 0 {
		session = 1
	}
	return &Client{conn: c, session: session}, nil
}

// Close closes the UDP socket.
func (c *Client) Close() error { return c.conn.Close() }

// Source references either a local file or inline data (text shares).
type Source struct {
	Path string
	Data []byte
}

type sendFileState struct {
	info   proto.DFileFileInfo
	source Source
	last   int
}

// Keep one read window across the whole batch, including retransmits.
type blockReader struct {
	file   *os.File
	path   string
	base   int64
	window []byte
}

func (r *blockReader) close() {
	if r.file != nil {
		r.file.Close()
		r.file = nil
	}
}

func (r *blockReader) block(st sendFileState, seq int) ([]byte, error) {
	start := int64(seq) * proto.DFileMaxData
	end := min(start+proto.DFileMaxData, int64(st.info.Size))
	if st.source.Path == "" {
		return st.source.Data[start:end], nil
	}
	if r.file == nil || r.path != st.source.Path {
		r.close()
		f, err := os.Open(st.source.Path)
		if err != nil {
			return nil, err
		}
		r.file = f
		r.path = st.source.Path
		r.window = r.window[:0]
	}
	if start < r.base || end > r.base+int64(len(r.window)) {
		if cap(r.window) == 0 {
			r.window = make([]byte, 256*proto.DFileMaxData)
		}
		r.base = start
		r.window = r.window[:min(int64(cap(r.window)), int64(st.info.Size)-start)]
		if _, err := r.file.ReadAt(r.window, start); err != nil {
			return nil, fmt.Errorf("read %s: %w", st.info.Name, err)
		}
	}
	return r.window[start-r.base : end-r.base], nil
}

func (c *Client) SendFiles(files []proto.DFileFileInfo, data [][]byte) error {
	sources := make([]Source, len(data))
	for i, b := range data {
		sources[i].Data = b
	}
	return c.SendSources(files, sources)
}

func (c *Client) SendSources(files []proto.DFileFileInfo, data []Source) error {
	if len(files) == 0 || len(files) > 65535 || len(files) != len(data) {
		return errors.New("dfile: invalid files/data length")
	}
	var reader blockReader
	defer reader.close()
	var totalBytes int64
	norm := make([]proto.DFileFileInfo, len(files))
	states := make([]sendFileState, len(files))
	byID := make(map[uint16]sendFileState, len(files))
	for i, f := range files {
		d := data[i]
		size := int64(len(d.Data))
		if d.Path != "" {
			stat, err := os.Stat(d.Path)
			if err != nil {
				return err
			}
			if !stat.Mode().IsRegular() {
				return fmt.Errorf("not a file: %s", f.Name)
			}
			size = stat.Size()
		}
		if uint64(size) != f.Size || size > int64(1<<32)*proto.DFileMaxData {
			return fmt.Errorf("dfile: invalid size for %q", f.Name)
		}
		if f.FileID == 0 {
			f.FileID = uint16(i + 1)
		}
		norm[i] = f
		totalBytes += size
		st := sendFileState{info: f, source: d, last: int((max(size, 1) - 1) / proto.DFileMaxData)}
		states[i] = st
		byID[f.FileID] = st
	}

	// 1. SETTING (type 8) handshake with retry.
	if err := c.exchangeSetting(); err != nil {
		return err
	}

	// 2. FILE_HEADER (type 1) -> wait FILE_HEADER_CONFIRM (type 2) with retry.
	if err := c.sendFileHeader(norm); err != nil {
		return err
	}

	// 3. FILE_DATA (type 4) segments.
	var sentBytes int64
	var pktCount uint32
	for _, st := range states {
		lastSeq := st.last
		for seq := 0; seq <= lastSeq; seq++ {
			blk, err := reader.block(st, seq)
			if err != nil {
				return err
			}
			if err := c.sendBlock(st.info.FileID, uint32(seq), lastSeq, blk); err != nil {
				return err
			}
			sentBytes += int64(len(blk))
			pktCount++
			if c.OnProgress != nil && (pktCount%16 == 0 || seq == lastSeq) {
				c.OnProgress(sentBytes, totalBytes)
			}
			if pktCount%32 == 0 {
				time.Sleep(200 * time.Microsecond)
			}
		}
	}

	// 4. Wait for type 5 (missing-block retransmit / OK) and type 6 (TRANSFER_DONE).
	if err := c.waitDoneAndRetransmit(&reader, states, byID); err != nil {
		return err
	}

	// 5. TRANSFER_DONE_ACK (type 7), repeated 3x as captured in udp23.txt.
	fin := &proto.DFileFrame{Type: proto.DFileTypeFinish, Session: c.session}
	for i := 0; i < 3; i++ {
		if err := c.write(fin); err != nil {
			return err
		}
		if i < 2 {
			time.Sleep(2 * time.Millisecond)
		}
	}
	return nil
}

func (c *Client) sendBlock(fileID uint16, seq uint32, lastSeq int, blk []byte) error {
	var flags byte
	switch {
	case int(seq) == lastSeq:
		flags = proto.DFileDataFlagLast // 0x03 (both single-block & last block of multi-block)
	case seq == 0:
		flags = proto.DFileDataFlagFirst // 0x00
	default:
		flags = proto.DFileDataFlagMid // 0x01
	}
	return c.write(&proto.DFileFrame{
		Type:    proto.DFileTypeData,
		Flags:   flags,
		Session: c.session,
		Payload: proto.EncodeDFileData(fileID, seq, blk),
	})
}

func (c *Client) write(f *proto.DFileFrame) error {
	_, err := c.conn.Write(f.Encode())
	return err
}

func (c *Client) read(timeout time.Duration) (*proto.DFileFrame, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 2048)
	n, err := c.conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return proto.DecodeDFileFrame(buf[:n])
}

func (c *Client) exchangeSetting() error {
	helloFrame := &proto.DFileFrame{
		Type:    proto.DFileTypeHello,
		Payload: proto.EncodeDFileSetting(proto.DFileMaxUDP),
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := c.write(helloFrame); err != nil {
			return err
		}
		waitUntil := time.Now().Add(400 * time.Millisecond)
		if waitUntil.After(deadline) {
			waitUntil = deadline
		}
		sawHello := false
		for time.Now().Before(waitUntil) {
			f, err := c.read(time.Until(waitUntil))
			if err != nil {
				break
			}
			switch f.Type {
			case proto.DFileTypeHello:
				sawHello = true
				return nil
			case proto.DFileTypeRespond:
				// Wait for the immediately following type-8 SETTING frame.
			}
		}
		if sawHello {
			return nil
		}
	}
	return errors.New("dfile: timeout waiting for setting response")
}

func (c *Client) sendFileHeader(files []proto.DFileFileInfo) error {
	listFrame := &proto.DFileFrame{
		Type:    proto.DFileTypeList,
		Session: c.session,
		Payload: proto.EncodeDFileListMany(files),
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := c.write(listFrame); err != nil {
			return err
		}
		waitUntil := time.Now().Add(400 * time.Millisecond)
		if waitUntil.After(deadline) {
			waitUntil = deadline
		}
		for time.Now().Before(waitUntil) {
			f, err := c.read(time.Until(waitUntil))
			if err != nil {
				break
			}
			if f.Type == proto.DFileTypeAck && f.Session == c.session {
				return nil
			}
		}
	}
	return errors.New("dfile: timeout waiting for file header confirm")
}

func (c *Client) waitDoneAndRetransmit(reader *blockReader, states []sendFileState, byID map[uint16]sendFileState) error {
	doneIDs := make(map[uint16]bool, len(states))
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem > 350*time.Millisecond {
			rem = 350 * time.Millisecond
		}
		f, err := c.read(rem)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				// Retransmit the tail block of each still-incomplete file
				// (as captured in udp23.txt) to prompt the receiver for type-5/type-6.
				for _, st := range states {
					if doneIDs[st.info.FileID] {
						continue
					}
					lastSeq := st.last
					blk, err := reader.block(st, lastSeq)
					if err != nil {
						return err
					}
					if err = c.sendBlock(st.info.FileID, uint32(lastSeq), lastSeq, blk); err != nil {
						return err
					}
				}
				continue
			}
			return fmt.Errorf("dfile: wait transfer done: %w", err)
		}
		switch f.Type {
		case proto.DFileTypeFlow5:
			missing := proto.DecodeDFileDataAckMissing(f.Payload)
			if len(missing) > 0 {
				deadline = time.Now().Add(15 * time.Second)
			}
			for i, m := range missing {
				if st, ok := byID[m.FileID]; ok && uint64(m.Seq) <= uint64(st.last) {
					blk, err := reader.block(st, int(m.Seq))
					if err != nil {
						return err
					}
					if err = c.sendBlock(st.info.FileID, m.Seq, st.last, blk); err != nil {
						return err
					}
					if i > 0 && i%32 == 0 {
						time.Sleep(200 * time.Microsecond)
					}
				}
			}
		case proto.DFileTypeFlow6:
			if f.Session == c.session {
				ids := proto.DecodeDFileTransferDone(f.Payload)
				if len(ids) == 0 {
					return nil
				}
				for _, id := range ids {
					doneIDs[id] = true
				}
				allDone := true
				for _, st := range states {
					if !doneIDs[st.info.FileID] {
						allDone = false
						break
					}
				}
				if allDone {
					return nil
				}
				deadline = time.Now().Add(15 * time.Second)
			}
		}
	}
	return errors.New("dfile: timeout waiting for transfer done (type 6)")
}
