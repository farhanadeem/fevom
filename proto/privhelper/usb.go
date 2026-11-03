package privhelper

import (
	"fmt"
	"strings"
)

const MethodUSBCapture = "usb.capture"

const USBConsentPath = "/Library/Application Support/dev.fevom/privhelper/usb.json"

const ProtocolUSB = 2

func Speaks(v int) bool { return v == ProtocolVersion || v == 1 }

type USBCaptureParams struct {
	RegistryID uint64 `json:"registry_id"`
	Vendor     uint16 `json:"vendor"`
	Product    uint16 `json:"product"`
	Serial     string `json:"serial,omitempty"`
	Location   uint32 `json:"location"`
}

type USBCaptured struct {
	Name  string `json:"name"`
	Speed string `json:"speed"`
	Asked bool   `json:"asked,omitempty"`
}

const (
	MaxUSBSerial = 255
)

func CheckUSBCapture(p USBCaptureParams) error {
	if p.RegistryID == 0 {
		return Refusal{Arg: "registry_id", Reason: "an I/O Registry entry ID is needed"}
	}
	if p.Location == 0 {
		return Refusal{Arg: "location", Reason: "a USB location ID is needed"}
	}
	if len(p.Serial) > MaxUSBSerial || strings.ContainsAny(p.Serial, "\x00\n") {
		return Refusal{Arg: "serial", Value: p.Serial, Reason: fmt.Sprintf("at most %d bytes, no NUL or newline", MaxUSBSerial)}
	}
	return nil
}
