package proto

import "testing"

// Command lines captured on the Wi-Fi Direct interface (streams 1 and 4).
var capturedDTCPLines = []string{
	"Huawei.DTCP.Version:700",
	"Huawei.DTCP.Version:900",
	"-1408717062",
	"previewOK",
	"confirm",
	"dfileCreateSocketServerReq",
	"DfileStartServerOk",
	"DfileFinishOk",
	"DfilePercent#100",
	"KeepAlive",
	"KeepAliveACK",
	"EndConnect",
	"finish",
	"spaceOK",
	"notEnoughSpace",
	"emptyOK",
	"reject",
	"rejectOK",
	"cancel",
	"cancelACK",
	"cancelOK",
	"finishOK",
	"SendPreviewRest",
	"Negotiate#1",
	"dfileCreateSocketServerPortReq",
	"dftpCreateNativeSocketRequest",
	"dftpCreateNativeSocketResponseNone",
	"dftpCreateNativeSocketResponseOk",
	"dftpCreateNativeClientSocket",
	"dftpCreateNativeServerSocket",
	"dftpsendOK",
	"DFTP_SEND_OVER",
	"dftptransPcs",
}

func TestDTCPCommandParse(t *testing.T) {
	want := map[string][2]string{
		"Huawei.DTCP.Version:700":    {"Huawei.DTCP.Version", "700"},
		"Huawei.DTCP.Version:900":    {"Huawei.DTCP.Version", "900"},
		"-1408717062":                {"session", "1408717062"},
		"previewOK":                  {"previewOK", ""},
		"confirm":                    {"confirm", ""},
		"dfileCreateSocketServerReq": {"dfileCreateSocketServerReq", ""},
		"DfileStartServerOk":         {"DfileStartServerOk", ""},
		"DfileFinishOk":              {"DfileFinishOk", ""},
		"DfilePercent#100":           {"DfilePercent", "100"},
		"KeepAlive":                  {"KeepAlive", ""},
	}
	for _, line := range capturedDTCPLines {
		c := ParseDTCPLine(line + "\n")
		if !IsDTCPCommand(c.Name) {
			t.Fatalf("%q: unknown command %q", line, c.Name)
		}
		if w, ok := want[line]; ok {
			if c.Name != w[0] || c.Arg != w[1] {
				t.Fatalf("%q: got %q/%q want %q/%q", line, c.Name, c.Arg, w[0], w[1])
			}
		}
	}
	// Encode round-trips.
	if string(EncodeDTCPLine(DTCPConfirm, "")) != "confirm\n" {
		t.Fatal("confirm encode")
	}
	if string(EncodeDTCPLine("DfilePercent", "100")) != "DfilePercent#100\n" {
		t.Fatal("percent encode")
	}
	if string(EncodeDTCPLine(DTCPNegotiate, "v2")) != "Negotiate#v2\n" {
		t.Fatal("negotiate encode")
	}
	if string(EncodeDTCPLine(DTCPVersionCmd, "900")) != "Huawei.DTCP.Version:900\n" {
		t.Fatal("version encode")
	}
}
