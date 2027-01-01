// SPDX-License-Identifier: MIT

//go:build windows

package npcap

import "testing"

// TestDeviceOf: the device is the one that carries the interface's GUID,
// whatever the descriptions say.
func TestDeviceOf(t *testing.T) {
	const a, b = "{4D36E972-E325-11CE-BFC1-08002BE10318}", "{0A1B2C3D-0001-0002-0003-000000000004}"
	devs := []Device{
		{Name: devicePrefix + a, Description: "Intel(R) Ethernet Connection"},
		{Name: devicePrefix + "{0a1b2c3d-0001-0002-0003-000000000004}", Description: "Realtek PCIe GbE"},
	}
	if got, ok := deviceOf(devs, b); !ok || got != devs[1].Name {
		t.Errorf("device %q %v", got, ok)
	}
	if got, ok := deviceOf(devs, "{00000000-0000-0000-0000-000000000000}"); ok {
		t.Errorf("device %q for a GUID no device has", got)
	}
	if got := formatGUID(0x4D36E972, 0xE325, 0x11CE, [8]byte{0xBF, 0xC1, 0x08, 0x00, 0x2B, 0xE1, 0x03, 0x18}); got != a {
		t.Errorf("GUID %s, want %s", got, a)
	}
	if got := formatGUID(0xA1B2C3D, 1, 2, [8]byte{0, 3, 0, 0, 0, 0, 0, 4}); got != b {
		t.Errorf("GUID %s, want %s", got, b)
	}
}
