package rdpdesktop

import (
	"encoding/binary"
	"unsafe"
)

// A 32-bit RT_ICON DIB. The bold shapes stay legible in a 16px tray.
// Both the color bitmap and the 1-bit AND mask store rows bottom up.
func iconBits(paused bool) []byte {
	const size, header = 32, 40
	const mask = header + size*size*4
	bits := make([]byte, mask+size*4)
	binary.LittleEndian.PutUint32(bits, header)
	binary.LittleEndian.PutUint32(bits[4:], size)
	binary.LittleEndian.PutUint32(bits[8:], size*2) // color + mask
	binary.LittleEndian.PutUint16(bits[12:], 1)     // planes
	binary.LittleEndian.PutUint16(bits[14:], 32)
	for y := range size {
		row := size - 1 - y
		for x := range size {
			dx, dy := max(0, 6-x, x-25), max(0, 6-y, y-25)
			if dx*dx+dy*dy > 36 {
				bits[mask+row*4+x/8] |= 0x80 >> (x % 8)
				continue
			}
			color := uint32(0xff1261c9)
			if paused {
				color = 0xffffbe32
				if y >= 6 && y < 26 && (x >= 8 && x < 14 || x >= 18 && x < 24) {
					color = 0xff172335
				}
			} else if y >= 6 && y < 12 && x >= 5 && x < 27 || y >= 12 && y < 26 && x >= 13 && x < 19 {
				color = 0xffffffff
			}
			binary.LittleEndian.PutUint32(bits[header+(row*size+x)*4:], color)
		}
	}
	return bits
}

func createTrayIcon(paused bool) uintptr {
	bits := iconBits(paused)
	icon, _, _ := createIconFromResource.Call(uintptr(unsafe.Pointer(&bits[0])), uintptr(len(bits)),
		1, 0x00030000, 32, 32, 0) // TRUE, Windows 3.0 resource version, unshared
	return icon
}
