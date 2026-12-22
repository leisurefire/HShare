package proto

import (
	"bytes"
	"sort"
	"testing"
)

// TestDFileOutOfOrderAndDuplicateReassembly verifies that out-of-order and
// duplicate DFile DATA frames decode and reassemble deterministically.
func TestDFileOutOfOrderAndDuplicateReassembly(t *testing.T) {
	orig := make([]byte, 181791)
	copy(orig, []byte("\x89PNG\r\n\x1a\n"))
	for i := 8; i < len(orig); i++ {
		orig[i] = byte((i*73 + 19) & 0xff)
	}

	var wire [][]byte
	wire = append(wire, (&DFileFrame{
		Type:    DFileTypeList,
		Session: 1,
		Payload: EncodeDFileList(1, DFileFileInfo{FileID: 1, Size: uint64(len(orig)), Name: "sample.png"}),
	}).Encode())

	var blocks [][]byte
	for off := 0; off < len(orig); off += DFileMaxData {
		end := off + DFileMaxData
		if end > len(orig) {
			end = len(orig)
		}
		blocks = append(blocks, orig[off:end])
	}
	// Emit in shuffled order with duplicates.
	order := make([]int, len(blocks))
	for i := range order {
		order[i] = (i * 37) % len(blocks)
	}
	order = append(order, 0, len(blocks)-1, 5)
	for _, seq := range order {
		flags := DFileDataFlagMid
		if seq == 0 {
			flags = DFileDataFlagFirst
		}
		if seq == len(blocks)-1 {
			flags = DFileDataFlagLast
		}
		wire = append(wire, (&DFileFrame{
			Type:    DFileTypeData,
			Flags:   flags,
			Session: 1,
			Payload: EncodeDFileData(1, uint32(seq), blocks[seq]),
		}).Encode())
	}

	type seg struct {
		seq  uint32
		data []byte
	}
	var segs []seg
	var infos []DFileFileInfo
	for _, pkt := range wire {
		f, err := DecodeDFileFrame(pkt)
		if err != nil {
			t.Fatalf("DecodeDFileFrame: %v", err)
		}
		switch f.Type {
		case DFileTypeList:
			l, err := DecodeDFileList(f.Payload)
			if err != nil {
				t.Fatal(err)
			}
			infos = append(infos, l...)
		case DFileTypeData:
			h, data, err := DecodeDFileData(f.Payload)
			if err != nil {
				t.Fatal(err)
			}
			segs = append(segs, seg{seq: h.Seq, data: data})
		}
	}
	if len(infos) != 1 || infos[0].Name != "sample.png" || infos[0].Size != uint64(len(orig)) {
		t.Fatalf("unexpected file list: %+v", infos)
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].seq < segs[j].seq })
	seen := map[uint32]bool{}
	var out []byte
	for _, s := range segs {
		if seen[s.seq] {
			continue
		}
		seen[s.seq] = true
		out = append(out, s.data...)
	}
	if !bytes.Equal(out, orig) {
		t.Fatalf("reassembled len=%d != want len=%d", len(out), len(orig))
	}
}
