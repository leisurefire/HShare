package proto

import (
	"fmt"
	"strings"
)

// DTCP text command channel over Wi-Fi Direct TCP:
// one TCP stream carries newline-terminated ASCII commands in both directions:
//
//	confirm, commonCmd, reject, previewOK, cancel, cancelACK, finish, spaceOK,
//	notEnoughSpace, emptyOK, dftpsendOK, dftpCreateNativeClientSocket,
//	dftpCreateNativeServerSocket, dfileCreateSocketServerReq,
//	DfileStartServerOk, DfileFinishOk, DfileBatchFinishOk, KeepConnect,
//	KeepAlive, KeepAliveACK, EndConnect, SendPreviewRest, ...
//
// Typical exchange (Phone -> PC file transfer):
//
//	PC:    Huawei.DTCP.Version:700\n
//	phone: Huawei.DTCP.Version:900\n
//	PC:    -1408717062\n                   (session id)
//	PC:    previewOK\n
//	PC:    confirm\n
//	phone: dfileCreateSocketServerReq\n
//	PC:    DfileStartServerOk\n
//	phone: DfileFinishOk\n
//
// Observed exchange (PC -> phone, text/file pull):
//
//	PC:    Huawei.DTCP.Version:900\n
//	phone: Huawei.DTCP.Version:700\n
//	PC:    -941712667\n
//	PC:    previewOK\n
//	PC:    confirm\n
//	phone: dfileCreateSocketServerReq\n
//	PC:    DfileStartServerOk\n
//	phone: DfilePercent#100\n
//	PC:    DfileFinishOk\n

const (
	DTCPVersionCmd     = "Huawei.DTCP.Version"
	DTCPVersionLegacy  = 200 // HONOR SynergyService legacy compatibility version
	DTCPVersionHuawei6 = 600 // Huawei PCManager v14 baseline DTCP version
	DTCPVersionPC      = 700 // captured: PC sends Huawei.DTCP.Version:700
	DTCPVersionHuawei8 = 800 // Huawei PCManager v14 enhanced DTCP version
	DTCPVersionPH      = 900 // captured: phone sends Huawei.DTCP.Version:900
)

// DTCP command names.
const (
	DTCPConfirm                  = "confirm"
	DTCPPreviewOK                = "previewOK"
	DTCPReject                   = "reject"
	DTCPRejectOK                 = "rejectOK"
	DTCPCancel                   = "cancel"
	DTCPCancelACK                = "cancelACK"
	DTCPCancelOK                 = "cancelOK"
	DTCPFinish                   = "finish"
	DTCPFinishOK                 = "finishOK"
	DTCPSpaceOK                  = "spaceOK"
	DTCPNotEnoughSpace           = "notEnoughSpace"
	DTCPEmptyOK                  = "emptyOK"
	DTCPSendPreviewRest          = "SendPreviewRest"
	DTCPNegotiate                = "Negotiate"
	DTCPDftpsendOK               = "dftpsendOK"
	DTCPDftpSendOver             = "DFTP_SEND_OVER"
	DTCPDftpTransPcs             = "dftptransPcs"
	DTCPDftpCreateNativeReq      = "dftpCreateNativeSocketRequest"
	DTCPDftpCreateNativeRespNone = "dftpCreateNativeSocketResponseNone"
	DTCPDftpCreateNativeRespOk   = "dftpCreateNativeSocketResponseOk"
	DTCPDftpCreateNativeClient   = "dftpCreateNativeClientSocket"
	DTCPDftpCreateNativeServer   = "dftpCreateNativeServerSocket"
	DTCPDfileStartServer         = "dfileCreateSocketServerReq"
	DTCPDfileStartServerPort     = "dfileCreateSocketServerPortReq"
	DTCPDfileStartOK             = "DfileStartServerOk"
	DTCPDfileFinishOK            = "DfileFinishOk"
	DTCPDfileBatchOK             = "DfileBatchFinishOk"
	DTCPKeepConnect              = "KeepConnect"
	DTCPKeepAlive                = "KeepAlive"
	DTCPKeepAliveACK             = "KeepAliveACK"
	DTCPEndConnect               = "EndConnect"
	DTCPCommonCmd                = "commonCmd"
)

// DTCPCommand is one decoded line of the DTCP text channel.
type DTCPCommand struct {
	Raw  string
	Name string // command name when known
	Arg  string // remainder after ':' or '#'
}

// ParseDTCPLine decodes a single newline-terminated DTCP command.
func ParseDTCPLine(line string) DTCPCommand {
	line = strings.TrimRight(line, "\r\n")
	c := DTCPCommand{Raw: line}
	switch {
	case strings.HasPrefix(line, DTCPVersionCmd+":"):
		c.Name = DTCPVersionCmd
		c.Arg = strings.TrimPrefix(line, DTCPVersionCmd+":")
	case strings.HasPrefix(line, "DfilePercent#"):
		c.Name = "DfilePercent"
		c.Arg = strings.TrimPrefix(line, "DfilePercent#")
	case line == "" || strings.HasPrefix(line, "-"):
		// Session id: "-<decimal>"
		c.Name = "session"
		c.Arg = strings.TrimPrefix(line, "-")
	default:
		if i := strings.IndexAny(line, ":#"); i >= 0 {
			c.Name = line[:i]
			c.Arg = line[i+1:]
		} else {
			c.Name = line
		}
	}
	return c
}

// IsDTCPCommand reports whether name is a known DTCP command or prefix.
func IsDTCPCommand(name string) bool {
	switch name {
	case DTCPConfirm, DTCPPreviewOK, DTCPReject, DTCPRejectOK,
		DTCPCancel, DTCPCancelACK, DTCPCancelOK,
		DTCPFinish, DTCPFinishOK, DTCPSpaceOK, DTCPNotEnoughSpace, DTCPEmptyOK,
		DTCPSendPreviewRest, DTCPNegotiate,
		DTCPDftpsendOK, DTCPDftpSendOver, DTCPDftpTransPcs,
		DTCPDftpCreateNativeReq, DTCPDftpCreateNativeRespNone, DTCPDftpCreateNativeRespOk,
		DTCPDftpCreateNativeClient, DTCPDftpCreateNativeServer,
		DTCPDfileStartServer, DTCPDfileStartServerPort, DTCPDfileStartOK, DTCPDfileFinishOK, DTCPDfileBatchOK,
		DTCPKeepConnect, DTCPKeepAlive, DTCPKeepAliveACK, DTCPEndConnect, DTCPCommonCmd,
		DTCPVersionCmd, "DfilePercent", "session":
		return true
	}
	return false
}

// EncodeDTCPLine serialises a command (adds trailing '\n').
func EncodeDTCPLine(name, arg string) []byte {
	if arg != "" {
		if name == "DfilePercent" || name == DTCPNegotiate {
			return []byte(name + "#" + arg + "\n")
		}
		return []byte(name + ":" + arg + "\n")
	}
	return []byte(name + "\n")
}

// DTCPProtocolVersion formats the version command value.
func DTCPProtocolVersion(v int) string { return fmt.Sprintf("%d", v) }
