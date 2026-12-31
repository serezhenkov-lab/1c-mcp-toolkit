package rdplaunch

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The new bundle uses one loopback port. It never searches for a service
// on another port or attaches to a process started by someone else.
const installedDebugPort = 18081

// DebugRegistration is supplied by the terminal owner or the signed installation.
type DebugRegistration struct {
	Server  Artifact `json:"server"`
	Version string   `json:"version"`
	Client  string   `json:"client"`
	Port    uint16   `json:"port"`
}

// DebugPreflight observes the registration at this instant only. The absence
// of a listener does not reserve the port or authorize a later launch.
func (c Config) DebugPreflight() string {
	d := c.Debug
	if c.Installed && d == nil {
		// With no launch target yet, report only the availability of the port.
		// The selected client's signed dbgs is checked again at start.
		return string(loopbackListener(installedDebugPort, 0))
	}
	if (!c.TestOnly && !c.Installed) || d == nil || (c.Installed && d.Port != installedDebugPort) || d.Port < 1024 || (d.Client != "1cv8" && d.Client != "1cv8c") {
		return "not_configured"
	}
	var client Artifact
	for _, a := range c.Platforms {
		if strings.EqualFold(filepath.Base(a.Path), d.Client+".exe") && strings.EqualFold(filepath.Dir(a.Path), filepath.Dir(d.Server.Path)) {
			if client.Path != "" {
				return "ambiguous"
			}
			client = a
		}
	}
	var files heldFiles
	defer files.close()
	if client.Path == "" || files.debugPair(client, d.Server, d.Version) != nil {
		return "platform_mismatch"
	}
	return string(loopbackListener(d.Port, 0))
}

// Debug checks belong to a local registration. No MCP input selects a
// directory, endpoint or PID. Retain both images until the launch ends.
func (files *heldFiles) debugPair(client, server Artifact, version string) error {
	if version == "" || !strings.EqualFold(filepath.Base(server.Path), "dbgs.exe") ||
		!strings.EqualFold(filepath.Dir(client.Path), filepath.Dir(server.Path)) {
		return ErrPlatform
	}
	p, err := files.platform(client, platformVersion)
	if err != nil || p.Version != version || !files.verify(server) || platformVersion(server.Path) != version {
		return ErrPlatform
	}
	return nil
}

type listenerState string

const (
	listenerUnknown listenerState = "unverified"
	listenerAbsent  listenerState = "absent"
	listenerOther   listenerState = "occupied"
	listenerOwned   listenerState = "listening"
)

// Windows SDK iprtrmib.h, tcpmib.h. Retain only a verdict for this single
// fixed IPv4 loopback endpoint, never a process list or the other owner's PID.
var tcpListeners = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

func loopbackListener(port uint16, pid uint32) listenerState {
	if port < 1024 {
		return listenerUnknown
	}
	const ownerPIDListener = 3
	return classifyListener(ownerTCPTable(ownerPIDListener), port, pid)
}

func ownerTCPTable(class uintptr) []byte {
	if tcpListeners.Find() != nil {
		return nil
	}
	size := uint32(4096)
	for range 4 {
		if size < 4 || size > 4<<20 {
			return nil
		}
		buf := make([]byte, size)
		code, _, _ := tcpListeners.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, windows.AF_INET, class, 0)
		if code == uintptr(windows.ERROR_INSUFFICIENT_BUFFER) {
			continue
		}
		if code != 0 || size > uint32(len(buf)) {
			return nil
		}
		return buf[:size]
	}
	return nil
}
func classifyListener(buf []byte, port uint16, pid uint32) listenerState {
	const row = 24
	if len(buf) < 4 || binary.LittleEndian.Uint32(buf) > uint32((len(buf)-4)/row) {
		return listenerUnknown
	}
	v := listenerAbsent
	for i := uint32(0); i < binary.LittleEndian.Uint32(buf); i++ {
		b := buf[4+i*row:][:row]
		if binary.BigEndian.Uint16(b[8:]) != port {
			continue
		}
		if pid == 0 || v != listenerAbsent || binary.LittleEndian.Uint32(b) != 2 ||
			binary.BigEndian.Uint32(b[4:]) != 0x7f000001 || binary.LittleEndian.Uint32(b[20:]) != pid {
			return listenerOther
		}
		v = listenerOwned
	}
	return v
}

// The process must be the same live kernel object before and after sampling.
// A listening socket by itself does not prove an application-level handshake.
func (p *Process) listener(port uint16) listenerState {
	v := listenerUnknown
	st := p.status(func(id uint32) (windowCheck, bool) {
		v = loopbackListener(port, id)
		return windowCheck{}, true
	})
	if st.State != "running" {
		return listenerUnknown
	}
	return v
}
