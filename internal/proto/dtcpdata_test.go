package proto

import (
	"bytes"
	"testing"
)

func TestDTCPDataFilePreviewRoundTrip(t *testing.T) {
	p := NewFilePreview("-941712667", "HonShare-PC", []DTCPPreviewFile{
		{FileName: "1.txt", Size: 148},
		{FileName: "report.pdf", RelPath: "docs", Size: 56438},
	})
	raw, err := p.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := ReadDTCPPreview(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadDTCPPreview: %v", err)
	}
	if got.SessionID != "-941712667" || got.TotalSize != 56586 || got.PreviewType != DTCPPreviewTypeFile ||
		got.SenderName != "HonShare-PC" || got.TotalFileCount != 2 || len(got.Files) != 2 {
		t.Fatalf("unexpected decoded preview: %+v", got)
	}
	if got.Files[0].FileName != "1.txt" || got.Files[0].MimeType != "notMedia" ||
		got.Files[1].FileName != "report.pdf" || got.Files[1].RelPath != "docs" {
		t.Fatalf("unexpected files: %+v", got.Files)
	}
	rebuilt, err := got.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rebuilt, raw) {
		t.Fatalf("re-encoded preview bytes differ (got %dB want %dB)", len(rebuilt), len(raw))
	}
}

func TestDTCPDataMediaPreviewAndHeaderImage(t *testing.T) {
	thumb := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xff, 0xd9}
	orig := &DTCPPreview{
		SessionID:     "-1408717062",
		TotalSize:     181791,
		ShareInfoType: DTCPShareInfoTypeFile,
		PreviewType:   DTCPPreviewTypeMedia,
		SenderName:    "Phone-Peer",
		PreviewName:   "photo.png",
		PreviewSize:   181791,
		Thumbnails:    [][]byte{thumb},
		ImageNum:      1,
		VideoNum:      0,
		ApkNum:        0,
		Files: []DTCPPreviewFile{{
			FileName: "photo.png",
			Size:     181791,
			MimeType: "image/*",
		}},
	}
	raw, err := orig.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadDTCPPreview(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if got.PreviewType != DTCPPreviewTypeMedia || got.ImageNum != 1 || len(got.Thumbnails) != 1 || !bytes.Equal(got.Thumbnails[0], thumb) {
		t.Fatalf("unexpected media preview: %+v", got)
	}
	if len(got.Files) != 1 || got.Files[0].FileName != "photo.png" || got.Files[0].MimeType != "image/*" {
		t.Fatalf("unexpected files: %+v", got.Files)
	}

	// Verify empty (0B) and non-empty header images round-trip cleanly.
	var buf bytes.Buffer
	if err := WriteDTCPHeaderImage(&buf, nil); err != nil {
		t.Fatal(err)
	}
	if img, err := ReadDTCPHeaderImage(&buf); err != nil || len(img) != 0 {
		t.Fatalf("empty header image: len=%d err=%v", len(img), err)
	}
	buf.Reset()
	if err := WriteDTCPHeaderImage(&buf, thumb); err != nil {
		t.Fatal(err)
	}
	if img, err := ReadDTCPHeaderImage(&buf); err != nil || !bytes.Equal(img, thumb) {
		t.Fatalf("avatar header image mismatch: len=%d err=%v", len(img), err)
	}
}
