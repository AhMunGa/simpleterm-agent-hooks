package picture

import (
	"bufio"
	"encoding/binary"
	"io"
)

// jpegHeader reads the segments of the JPEG r starts with up to its image data: the EXIF
// orientation (1 to 8; 1 when there is none) and whether the image is progressive, which
// takes more memory to decode.
func jpegHeader(r *bufio.Reader) (orientation int, progressive bool) {
	orientation = 1
	var two [2]byte
	if _, err := io.ReadFull(r, two[:]); err != nil || two != [2]byte{0xFF, 0xD8} {
		return
	}
	exif := false
	for {
		// A marker: 0xFF (fill bytes may repeat it), then its kind.
		c, err := r.ReadByte()
		if err != nil || c != 0xFF {
			return
		}
		for c == 0xFF {
			if c, err = r.ReadByte(); err != nil {
				return
			}
		}
		switch {
		case c == 0xD8 || (c >= 0xD0 && c <= 0xD7) || c == 0x01:
			continue // no length
		case c == 0xDA || c == 0xD9:
			return // the image data, or the end
		case c == 0xC2 || c == 0xC6 || c == 0xCA || c == 0xCE:
			progressive = true
		}
		if _, err := io.ReadFull(r, two[:]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(two[:])) - 2
		if n < 0 {
			return
		}
		if c != 0xE1 || exif {
			if _, err := r.Discard(n); err != nil {
				return
			}
			continue
		}
		seg := make([]byte, n)
		if _, err := io.ReadFull(r, seg); err != nil {
			return
		}
		if o, ok := exifOrientation(seg); ok {
			orientation, exif = o, true
		}
	}
}

// exifOrientation reads the orientation from an APP1 segment's data ("Exif\0\0" and a TIFF
// structure). ok is false for an APP1 that is not EXIF (XMP).
func exifOrientation(seg []byte) (o int, ok bool) {
	tiff, found := cut(seg, "Exif\x00\x00")
	if !found || len(tiff) < 8 {
		return 1, false
	}
	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1, true
	}
	if order.Uint16(tiff[2:]) != 42 {
		return 1, true
	}
	at := int(order.Uint32(tiff[4:]))
	if at < 8 || at+2 > len(tiff) {
		return 1, true
	}
	n := int(order.Uint16(tiff[at:]))
	for i := range n {
		e := at + 2 + i*12
		if e+12 > len(tiff) {
			break
		}
		if order.Uint16(tiff[e:]) != 0x0112 {
			continue
		}
		if order.Uint16(tiff[e+2:]) != 3 { // SHORT
			return 1, true
		}
		if v := int(order.Uint16(tiff[e+8:])); v >= 1 && v <= 8 {
			return v, true
		}
		return 1, true
	}
	return 1, true
}

func cut(b []byte, prefix string) ([]byte, bool) {
	if len(b) < len(prefix) || string(b[:len(prefix)]) != prefix {
		return nil, false
	}
	return b[len(prefix):], true
}
