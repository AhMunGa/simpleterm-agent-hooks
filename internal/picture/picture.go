// Package picture makes the smaller copy of an image file that the SimpleTerm app shows
// instead of the file (simpleterm-hook image preview): read, decoded, turned upright, made
// smaller and encoded again, all in memory. Nothing is written anywhere, and only pixels go
// out: no EXIF (GPS included), ICC profile or text chunk of the file.
package picture

import (
	"bufio"
	"bytes"
	"errors"
	"image"
	"image/color"
	_ "image/gif" // the first frame of a GIF
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
)

const (
	// DefaultMax is the long side, in pixels, of a picture when nothing else is asked.
	DefaultMax = 1600
	// MinSide and MaxSide bound the long side that can be asked.
	MinSide = 16
	MaxSide = 4096
	// MaxPixels is the most pixels a file may have by its header, and MaxDecodeBytes the most
	// memory its decoded pixels may take by the header's kind of image (a 16-bit PNG takes 8
	// bytes a pixel, a progressive JPEG up to 15). A file over either is not decoded, so a
	// small file that claims a huge image cannot take the memory of a server where agents run.
	MaxPixels      = 50_000_000
	MaxDecodeBytes = 200 << 20
	// Quality of the JPEG pictures.
	Quality = 80
)

// Problem is why a file has no picture; its text is the word of the answer.
type Problem string

func (p Problem) Error() string { return string(p) }

// The words of an answer without a picture.
const (
	Missing = Problem("missing") // no such file
	Denied  = Problem("denied")  // it cannot be read
	NotFile = Problem("notfile") // a folder, a device, a pipe
	Big     = Problem("big")     // more than MaxPixels or MaxDecodeBytes
	Format  = Problem("format")  // not a PNG, JPEG or GIF, or a damaged one
	Failed  = Problem("error")   // anything else
)

// Picture is the smaller copy of one file.
type Picture struct {
	Type          string // "jpeg", or "png" for a picture with transparent parts
	Data          []byte
	Width, Height int
	// SrcWidth and SrcHeight are the file's own size, upright.
	SrcWidth, SrcHeight int
	// Size and MTime (Unix nanoseconds) are the file's when it was opened.
	Size  int64
	MTime int64
}

// Side is n as a long side that can be asked: def for 0, else within MinSide and MaxSide.
func Side(n, def int) int {
	if n == 0 {
		n = def
	}
	return min(max(n, MinSide), MaxSide)
}

// Expand gives ~ and ~/x as the home folder and x in it.
func Expand(path string) string {
	rest, ok := strings.CutPrefix(path, "~")
	if !ok || (rest != "" && rest[0] != '/' && rest[0] != filepath.Separator) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	return filepath.Join(home, rest)
}

// Stamp is the size and modification time of the file at path.
func Stamp(path string) (size, mtime int64, err error) {
	info, err := os.Stat(Expand(path))
	if err != nil {
		return 0, 0, problemOf(err)
	}
	if !info.Mode().IsRegular() {
		return 0, 0, NotFile
	}
	return info.Size(), info.ModTime().UnixNano(), nil
}

func problemOf(err error) Problem {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Missing
	case errors.Is(err, fs.ErrPermission):
		return Denied
	}
	return Failed
}

// Make reads the image file at path and gives it with its long side at most side pixels
// (Side). A smaller image keeps its size. The error is always a Problem.
func Make(path string, side int) (*Picture, error) {
	side = Side(side, DefaultMax)
	f, info, err := open(Expand(path))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 64<<10)
	// The header alone first: its size decides whether the pixels are decoded at all.
	cfg, format, err := image.DecodeConfig(r)
	if err != nil {
		return nil, Format
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, Format
	}
	orientation, progressive := 1, false
	if format == "jpeg" {
		if err := rewind(f, r); err != nil {
			return nil, Failed
		}
		orientation, progressive = jpegHeader(r)
	}
	if px := int64(cfg.Width) * int64(cfg.Height); px > MaxPixels || px*bytesPerPixel(cfg.ColorModel, progressive) > MaxDecodeBytes {
		return nil, Big
	}
	if err := rewind(f, r); err != nil {
		return nil, Failed
	}
	src, _, err := image.Decode(r)
	if err != nil {
		return nil, Format
	}
	if cfg.Width*cfg.Height > 4_000_000 {
		// A large image's memory goes back before the next file of a batch is read.
		defer debug.FreeOSMemory()
	}
	return encode(src, orientation, side, info)
}

// bytesPerPixel is the most memory a pixel of an image of model m takes while it is decoded:
// the decoded image, and for a progressive JPEG its coefficients (an int32 for every sample
// of every component, at most as many as the pixels).
func bytesPerPixel(m color.Model, progressive bool) int64 {
	var n, components int64 = 4, 3
	switch m {
	case color.RGBA64Model, color.NRGBA64Model:
		n = 8
	case color.Gray16Model:
		n = 2
	case color.GrayModel:
		n, components = 1, 1
	case color.YCbCrModel:
		n = 3 // 4:4:4 at most
	case color.CMYKModel:
		n, components = 4, 4
	}
	if _, ok := m.(color.Palette); ok {
		n = 1
	}
	if progressive {
		n += 4 * components
	}
	return n
}

// open opens a regular file only: a pipe or a device could block the read for ever.
func open(path string) (*os.File, fs.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, problemOf(err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, NotFile
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, problemOf(err)
	}
	// What was opened counts, should the name have moved meanwhile.
	if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, NotFile
	}
	return f, info, nil
}

func rewind(f *os.File, r *bufio.Reader) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r.Reset(f)
	return nil
}

func encode(src image.Image, orientation, side int, info fs.FileInfo) (*Picture, error) {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	turned := orientation >= 5 && orientation <= 8
	uw, uh := sw, sh // upright
	if turned {
		uw, uh = sh, sw
	}
	tw, th := fit(uw, uh, side)
	if turned {
		tw, th = th, tw
	}
	opaque := isOpaque(src)
	m := scale(src, tw, th, opaque)
	m = orient(m, orientation)
	p := &Picture{
		Width: m.Rect.Dx(), Height: m.Rect.Dy(), SrcWidth: uw, SrcHeight: uh,
		Size: info.Size(), MTime: info.ModTime().UnixNano(),
	}
	var out bytes.Buffer
	var err error
	if opaque {
		p.Type = "jpeg"
		err = jpeg.Encode(&out, (*image.RGBA)(m), &jpeg.Options{Quality: Quality})
	} else {
		p.Type = "png"
		err = (&png.Encoder{CompressionLevel: png.DefaultCompression}).Encode(&out, (*image.NRGBA)(m))
	}
	if err != nil {
		return nil, Failed
	}
	p.Data = out.Bytes()
	return p, nil
}

// fit is w×h made to fit within side×side, never larger, at least 1×1.
func fit(w, h, side int) (int, int) {
	long := max(w, h)
	if long <= side {
		return w, h
	}
	f := float64(side) / float64(long)
	return max(1, int(float64(w)*f+0.5)), max(1, int(float64(h)*f+0.5))
}

func isOpaque(m image.Image) bool {
	if o, ok := m.(interface{ Opaque() bool }); ok {
		return o.Opaque()
	}
	return false
}
