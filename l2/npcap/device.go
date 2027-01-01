// SPDX-License-Identifier: MIT

//go:build windows

package npcap

import (
	"fmt"
	"strings"
)

// Device is an Npcap capture device.
type Device struct {
	// Name is the device name, \Device\NPF_{GUID}.
	Name        string
	Description string
}

// devicePrefix is what comes before the GUID in a device name.
const devicePrefix = `\Device\NPF_`

// deviceOf returns the name of the capture device of the interface with a
// GUID. Its description says nothing certain: "Ethernet" is part of many.
func deviceOf(devs []Device, guid string) (string, bool) {
	for _, d := range devs {
		if strings.EqualFold(d.Name, devicePrefix+guid) {
			return d.Name, true
		}
	}
	return "", false
}

// formatGUID writes a GUID as Windows does in device names.
func formatGUID(d1 uint32, d2, d3 uint16, d4 [8]byte) string {
	return fmt.Sprintf("{%08X-%04X-%04X-%X-%X}", d1, d2, d3, d4[:2], d4[2:])
}
