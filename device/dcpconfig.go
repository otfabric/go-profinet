// SPDX-License-Identifier: MIT

package device

import (
	"fmt"
	"strings"

	"github.com/otfabric/go-profinet"
	"github.com/otfabric/go-profinet/dcp"
)

// validateDHCP checks the configured DHCP options: each encodable, no code
// twice.
func validateDHCP(opts []dcp.DHCPParameter) error {
	seen := map[uint8]bool{}
	for _, p := range opts {
		if err := p.Validate(); err != nil {
			return fmt.Errorf("device: %w", err)
		}
		if seen[p.Code] {
			return fmt.Errorf("device: %w: DHCP option %d configured twice", profinet.ErrInvalidConfig, p.Code)
		}
		seen[p.Code] = true
	}
	return nil
}

// fitsIdentify reports whether the identity fits an Identify response,
// under the longest station name it may be given.
func fitsIdentify(id dcp.Identity) bool {
	id.NameOfStation = strings.Repeat("n", maxStationName)
	// The answer to a Get of everything has the MAC address as well.
	f := dcp.Frame{Blocks: append(id.Blocks(), dcp.Block{ID: dcp.IPMAC, HasInfo: true, Data: make([]byte, 6)})}
	_, err := f.AppendTo(nil)
	return err == nil
}

// maxStationName is the longest name of station, in octets.
const maxStationName = 240

// cloneDHCP copies DHCP options, data included.
func cloneDHCP(opts []dcp.DHCPParameter) []dcp.DHCPParameter {
	if len(opts) == 0 {
		return nil
	}
	out := make([]dcp.DHCPParameter, len(opts))
	for i, p := range opts {
		out[i] = dcp.DHCPParameter{Code: p.Code, Data: append([]byte(nil), p.Data...)}
	}
	return out
}

// SetDHCP passes a DCP Set of a DHCP option to Config.SetDHCP and reports
// the new value from then on. Without Config.SetDHCP the Set is refused.
func (s station) SetDHCP(p dcp.DHCPParameter, permanent bool) dcp.BlockError {
	d := s.d
	if d.cfg.SetDHCP == nil {
		return dcp.BlockErrorOptionUnsupported
	}
	release, ok := d.holdSet(nil)
	if !ok {
		return dcp.BlockErrorSetNotPossible
	}
	defer release()
	id := s.Identity()
	id.DHCP = setDHCP(id.DHCP, p)
	if !fitsIdentify(id) {
		return dcp.BlockErrorResource
	}
	decide := func() dcp.BlockError { return d.cfg.SetDHCP(p, permanent) }
	var code dcp.BlockError
	if permanent {
		// A refused Set leaves the stored options as they were.
		code = d.persistSet(nil, func(st *persisted) error {
			st.DHCP = setDHCP(st.DHCP, p)
			// What the device starts with has to fit too: an option set for
			// now only may be smaller than the stored one it hides.
			id.DHCP = cloneDHCP(d.cfg.DHCP)
			for _, o := range st.DHCP {
				id.DHCP = setDHCP(id.DHCP, o)
			}
			if !fitsIdentify(id) {
				return errSetRefused
			}
			return nil
		}, decide)
	} else {
		code = decide()
	}
	if code != dcp.BlockErrorNone {
		return code
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dhcp = setDHCP(d.dhcp, p)
	return dcp.BlockErrorNone
}

// DHCP returns the DHCP options the device reports in DCP.
func (d *Device) DHCP() []dcp.DHCPParameter {
	d.mu.Lock()
	defer d.mu.Unlock()
	return cloneDHCP(d.dhcp)
}
