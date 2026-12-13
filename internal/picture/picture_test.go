package picture

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// solid is a w×h image whose top-left quarter is red and the rest blue, opaque or not.
func solid(w, h int, alpha uint8) *image.NRGBA {
	m := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.NRGBA{0, 0, 255, alpha}
			if x < w/2 && y < h/2 {
				c = color.NRGBA{255, 0, 0, alpha}
			}
			m.SetNRGBA(x, y, c)
		}
	}
	return m
}

func writePNG(t *testing.T, path string, m image.Image) {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, b.Bytes())
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// exifJPEG is m as a JPEG with an EXIF segment: the orientation o, a description and a GPS
// directory with the latitude reference, the description holding "SECRET".
func exifJPEG(t *testing.T, m image.Image, o int) []byte {
	t.Helper()
	var j bytes.Buffer
	if err := jpeg.Encode(&j, m, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	le := binary.LittleEndian
	var tiff bytes.Buffer
	tiff.WriteString("II")
	_ = binary.Write(&tiff, le, uint16(42))
	_ = binary.Write(&tiff, le, uint32(8))
	// IFD0 at 8: three entries and the next IFD (none); the GPS IFD; the description's text.
	const n0 = 3
	gpsAt := uint32(8 + 2 + n0*12 + 4)
	textAt := gpsAt + 2 + 1*12 + 4
	entry := func(tag, typ uint16, count, value uint32) {
		_ = binary.Write(&tiff, le, tag)
		_ = binary.Write(&tiff, le, typ)
		_ = binary.Write(&tiff, le, count)
		_ = binary.Write(&tiff, le, value)
	}
	_ = binary.Write(&tiff, le, uint16(n0))
	entry(0x010E, 2, 14, textAt) // ImageDescription
	entry(0x0112, 3, 1, uint32(o))
	entry(0x8825, 4, 1, gpsAt) // GPS IFD
	_ = binary.Write(&tiff, le, uint32(0))
	_ = binary.Write(&tiff, le, uint16(1))
	entry(0x0001, 2, 2, uint32('N')) // GPSLatitudeRef
	_ = binary.Write(&tiff, le, uint32(0))
	tiff.WriteString("SECRET-PLACE\x00\x00")
	seg := append([]byte("Exif\x00\x00"), tiff.Bytes()...)
	var out bytes.Buffer
	out.Write(j.Bytes()[:2]) // SOI
	out.Write([]byte{0xFF, 0xE1})
	_ = binary.Write(&out, binary.BigEndian, uint16(len(seg)+2))
	out.Write(seg)
	out.Write(j.Bytes()[2:])
	return out.Bytes()
}

// bombPNG is an 8-bit RGBA PNG whose header claims w×h and that has no pixels.
func bombPNG(w, h uint32) []byte { return bombPNGDepth(w, h, 8) }

func bombPNGDepth(w, h uint32, depth byte) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr, w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = depth, 6 // RGBA
	chunk := func(kind string, data []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(kind)
		b.Write(data)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), data...)))
	}
	chunk("IHDR", ihdr)
	chunk("IEND", nil)
	return b.Bytes()
}

type frame struct {
	word string
	f    []string
	data []byte
}

// readAnswer parses Serve's output as the app does.
func readAnswer(t *testing.T, out []byte) (n int, frames []frame) {
	t.Helper()
	r := bufio.NewReader(bytes.NewReader(out))
	line := func() string {
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("answer cut: %q", s)
		}
		return strings.TrimSuffix(s, "\n")
	}
	h := strings.Fields(line())
	if len(h) != 2 || h[0] != "stp1" {
		t.Fatalf("header %q", h)
	}
	n, _ = strconv.Atoi(h[1])
	for k := 0; ; k++ {
		l := line()
		if l == "stp1 end" {
			break
		}
		f := strings.Fields(l)
		if f[0] != strconv.Itoa(k) {
			t.Fatalf("frame %d named %q", k, l)
		}
		fr := frame{word: f[1], f: f}
		if f[1] == "ok" {
			size, _ := strconv.Atoi(f[3])
			fr.data = make([]byte, size)
			if _, err := io.ReadFull(r, fr.data); err != nil {
				t.Fatal(err)
			}
		}
		frames = append(frames, fr)
	}
	if rest, _ := io.ReadAll(r); len(rest) > 0 {
		t.Fatalf("after the end: %q", rest)
	}
	return n, frames
}

func serve(t *testing.T, lines ...string) (int, []frame) {
	t.Helper()
	var out bytes.Buffer
	if err := Serve(strings.NewReader(strings.Join(lines, "\n")+"\n"), &out, DefaultMax); err != nil {
		t.Fatal(err)
	}
	return readAnswer(t, out.Bytes())
}

func TestServeAnswersEveryRequestInOrder(t *testing.T) {
	d := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writePNG(t, filepath.Join(d, "wide.png"), solid(3000, 1000, 255))
	writePNG(t, filepath.Join(d, "clear.png"), solid(64, 64, 128))
	// Names a shell or PowerShell would read: they come on standard input, never as words.
	odd := filepath.Join(d, "it's $HOME %PATH% \x60x\x60 ; & 한글.png")
	writePNG(t, odd, solid(40, 30, 255))
	writePNG(t, filepath.Join(home, "pics", "mine.png"), solid(20, 10, 255))
	writeFile(t, filepath.Join(d, "notes.txt"), []byte("not an image"))
	writeFile(t, filepath.Join(d, "bomb.png"), bombPNG(60000, 60000))
	if err := os.Mkdir(filepath.Join(d, "folder.png"), 0o755); err != nil {
		t.Fatal(err)
	}
	n, fr := serve(t,
		"512 0 0 "+filepath.Join(d, "wide.png"),
		"0 0 0 "+filepath.Join(d, "clear.png"),
		"64 0 0 "+odd,
		"0 0 0 ~/pics/mine.png",
		"0 0 0 "+filepath.Join(d, "notes.txt"),
		"0 0 0 "+filepath.Join(d, "bomb.png"),
		"0 0 0 "+filepath.Join(d, "folder.png"),
		"0 0 0 "+filepath.Join(d, "gone.png"),
		"x 0 0 /a",
		"512 0 0",
		"\r",
	)
	want := []string{"ok", "ok", "ok", "ok", "format", "big", "notfile", "missing", "bad", "bad"}
	if n != len(want) || len(fr) != len(want) {
		t.Fatalf("%d requests, %d answers: %+v", n, len(fr), fr)
	}
	for k, w := range want {
		if fr[k].word != w {
			t.Errorf("request %d: %q, want %q", k, fr[k].f, w)
		}
	}
	// "<k> ok <type> <bytes> <w> <h> <srcw> <srch> <size> <mtime>"
	if got := fr[0].f[2] + " " + strings.Join(fr[0].f[4:8], " "); got != "jpeg 512 171 3000 1000" {
		t.Errorf("wide: %s", got)
	}
	if fr[1].f[2] != "png" {
		t.Errorf("a picture with transparent parts is a PNG: %q", fr[1].f)
	}
	if got := strings.Join(fr[2].f[4:8], " "); got != "40 30 40 30" {
		t.Errorf("a smaller image keeps its size: %s", got)
	}
	for k := range 4 {
		m, format, err := image.Decode(bytes.NewReader(fr[k].data))
		if err != nil || format != fr[k].f[2] || strconv.Itoa(m.Bounds().Dx()) != fr[k].f[4] {
			t.Errorf("picture %d: %v %s", k, err, format)
		}
	}
}

func TestSameWhenTheFileDidNotChange(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.png")
	writePNG(t, p, solid(100, 50, 255))
	_, fr := serve(t, "0 0 0 "+p)
	size, mtime := fr[0].f[8], fr[0].f[9]
	if st, _ := os.Stat(p); size != strconv.FormatInt(st.Size(), 10) {
		t.Fatalf("size %s", size)
	}
	_, fr = serve(t, "0 "+size+" "+mtime+" "+p)
	if fr[0].word != "same" || len(fr[0].f) != 2 {
		t.Fatalf("unchanged: %q", fr[0].f)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p, later, later); err != nil {
		t.Fatal(err)
	}
	if _, fr = serve(t, "0 "+size+" "+mtime+" "+p); fr[0].word != "ok" {
		t.Fatalf("changed: %q", fr[0].f)
	}
}

func TestOrientationTurnsThePictureUpright(t *testing.T) {
	// Where the red quarter of a 40×20 image ends up: left or right, top or bottom.
	want := map[int]string{1: "LT", 2: "RT", 3: "RB", 4: "LB", 5: "LT", 6: "RT", 7: "RB", 8: "LB"}
	for o := 1; o <= 8; o++ {
		p := filepath.Join(t.TempDir(), "o.jpg")
		writeFile(t, p, exifJPEG(t, solid(40, 20, 255), o))
		pic, err := Make(p, MaxSide)
		if err != nil {
			t.Fatal(err)
		}
		w, h := 40, 20
		if o >= 5 {
			w, h = 20, 40
		}
		if pic.Width != w || pic.Height != h || pic.SrcWidth != w || pic.SrcHeight != h {
			t.Errorf("o=%d: %dx%d of %dx%d", o, pic.Width, pic.Height, pic.SrcWidth, pic.SrcHeight)
		}
		m, err := jpeg.Decode(bytes.NewReader(pic.Data))
		if err != nil {
			t.Fatal(err)
		}
		red := func(x, y int) bool {
			r, g, b, _ := m.At(x, y).RGBA()
			return r>>8 > 180 && g>>8 < 80 && b>>8 < 80
		}
		got := ""
		for _, c := range []struct {
			x, y int
			at   string
		}{{w / 4, h / 4, "LT"}, {w * 3 / 4, h / 4, "RT"}, {w * 3 / 4, h * 3 / 4, "RB"}, {w / 4, h * 3 / 4, "LB"}} {
			if red(c.x, c.y) {
				got += c.at
			}
		}
		if got != want[o] {
			t.Errorf("orientation %d: red at %q, want %q", o, got, want[o])
		}
	}
}

func TestNothingOfTheFileButItsPixels(t *testing.T) {
	p := filepath.Join(t.TempDir(), "photo.jpg")
	src := exifJPEG(t, solid(800, 600, 255), 6)
	if !bytes.Contains(src, []byte("SECRET-PLACE")) {
		t.Fatal("the test file has no EXIF")
	}
	writeFile(t, p, src)
	for _, side := range []int{512, MaxSide} {
		pic, err := Make(p, side)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"Exif", "SECRET", "\xff\xe1"} {
			if bytes.Contains(pic.Data, []byte(s)) {
				t.Errorf("side %d: the picture holds %q", side, s)
			}
		}
	}
}

func TestHugeHeaderIsNotDecoded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bomb.png")
	writeFile(t, p, bombPNG(100000, 100000))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := Make(p, 512); err != Big {
		t.Fatalf("%v, want big", err)
	}
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 8<<20 {
		t.Errorf("%d bytes allocated for a header", grew)
	}
	// Just over the limit, and a file whose pixels are missing.
	writeFile(t, p, bombPNG(10000, MaxPixels/10000+1))
	if _, err := Make(p, 512); err != Big {
		t.Fatalf("%v, want big", err)
	}
	writeFile(t, p, bombPNG(100, 100))
	if _, err := Make(p, 512); err != Format {
		t.Fatalf("%v, want format", err)
	}
}

func TestDecodeMemoryByKindOfImage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x")
	// 49 million pixels: 196 MB as 8-bit RGBA passes the header check (and fails on its
	// missing pixels), 392 MB as 16-bit does not.
	for _, c := range []struct {
		data []byte
		want error
	}{
		{bombPNGDepth(7000, 7000, 8), Format},
		{bombPNGDepth(7000, 7000, 16), Big},
		// 36 million pixels of YCbCr: 108 MB baseline, 540 MB progressive.
		{jpegSOF(0xC0, 6000, 6000), Format},
		{jpegSOF(0xC2, 6000, 6000), Big},
	} {
		writeFile(t, p, c.data)
		if _, err := Make(p, 512); err != c.want {
			t.Errorf("%x: %v, want %v", c.data[:20], err, c.want)
		}
	}
}

// jpegSOF is a JPEG of a start-of-frame marker sof, w×h with three components, a scan
// header and no image data.
func jpegSOF(sof byte, w, h uint16) []byte {
	b := []byte{0xFF, 0xD8, 0xFF, sof, 0, 17, 8, byte(h >> 8), byte(h), byte(w >> 8), byte(w), 3}
	for id := byte(1); id <= 3; id++ {
		b = append(b, id, 0x11, 0)
	}
	b = append(b, 0xFF, 0xDA, 0, 12, 3, 1, 0, 2, 0x11, 3, 0x11, 0, 63, 0)
	return append(b, 0xFF, 0xD9)
}

func TestRequestLines(t *testing.T) {
	var in strings.Builder
	in.WriteString("\xef\xbb\xbf512 1 2 /a b/c d.png\r\n\n")
	in.WriteString("0 0 0 /" + strings.Repeat("x", MaxLine) + "\n")
	for k := range MaxRequests + 5 {
		fmt.Fprintf(&in, "0 0 0 /f%d\n", k)
	}
	q := ReadRequests(strings.NewReader(in.String()))
	if len(q) != MaxRequests {
		t.Fatalf("%d requests", len(q))
	}
	if q[0] != (Request{Side: 512, Size: 1, MTime: 2, Path: "/a b/c d.png"}) {
		t.Errorf("first: %+v", q[0])
	}
	if !q[1].bad || q[2].Path != "/f0" {
		t.Errorf("a line too long is one bad request: %+v %+v", q[1], q[2])
	}
	for _, l := range []string{"-1 0 0 /a", "0 -1 0 /a", "0 0 0 ", "0 0 /a", "0 0 0 /a\x00b"} {
		if !parse(l).bad {
			t.Errorf("%q read as %+v", l, parse(l))
		}
	}
}

func TestFit(t *testing.T) {
	for _, c := range [][5]int{{3000, 1000, 512, 512, 171}, {1000, 3000, 512, 171, 512}, {400, 300, 512, 400, 300}, {10000, 1, 512, 512, 1}} {
		if w, h := fit(c[0], c[1], c[2]); w != c[3] || h != c[4] {
			t.Errorf("fit(%d, %d, %d) = %d, %d", c[0], c[1], c[2], w, h)
		}
	}
	if Side(0, 1600) != 1600 || Side(1, 1600) != MinSide || Side(99999, 1600) != MaxSide {
		t.Error("Side")
	}
}

func TestRowReadersMatchAt(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	b := image.Rect(3, 2, 10, 6)
	fill := func(pix []uint8) {
		for i := range pix {
			pix[i] = uint8(r.IntN(256))
		}
	}
	rgba, nrgba, gray := image.NewRGBA(b), image.NewNRGBA(b), image.NewGray(b)
	rgba64, nrgba64, gray16, cmyk := image.NewRGBA64(b), image.NewNRGBA64(b), image.NewGray16(b), image.NewCMYK(b)
	for _, p := range [][]uint8{nrgba.Pix, gray.Pix, nrgba64.Pix, gray16.Pix, cmyk.Pix} {
		fill(p)
	}
	// Premultiplied pixels hold no colour above their alpha.
	for i := 0; i < len(rgba.Pix); i += 4 {
		a := uint8(r.IntN(256))
		rgba.Pix[i], rgba.Pix[i+1], rgba.Pix[i+2], rgba.Pix[i+3] = a/2, a/3, a, a
	}
	for i := 0; i < len(rgba64.Pix); i += 8 {
		rgba64.Pix[i+6], rgba64.Pix[i+7] = 0xFF, 0xFF
		fill(rgba64.Pix[i : i+6])
	}
	ycc := image.NewYCbCr(b, image.YCbCrSubsampleRatio420)
	fill(ycc.Y)
	fill(ycc.Cb)
	fill(ycc.Cr)
	pal := image.NewPaletted(b, color.Palette{color.NRGBA{1, 2, 3, 255}, color.NRGBA{200, 100, 50, 128}})
	for i := range pal.Pix {
		pal.Pix[i] = uint8(r.IntN(2))
	}
	for _, m := range []image.Image{rgba, nrgba, gray, rgba64, nrgba64, gray16, cmyk, ycc, pal} {
		read := rowReader(m)
		line := make([]float32, b.Dx()*4)
		for y := b.Min.Y; y < b.Max.Y; y++ {
			read(y, b.Min.X, line)
			for x := range b.Dx() {
				cr, cg, cb, ca := m.At(b.Min.X+x, y).RGBA()
				want := []float32{float32(cr) / 257, float32(cg) / 257, float32(cb) / 257, float32(ca) / 257}
				for i, w := range want {
					if d := line[x*4+i] - w; d > 1.01 || d < -1.01 {
						t.Fatalf("%T at %d,%d channel %d: %v, want %v", m, x, y, i, line[x*4+i], w)
					}
				}
			}
		}
	}
}

func TestScaleAveragesTheArea(t *testing.T) {
	// White and black columns made half as wide are grey; a transparent pixel adds nothing to
	// the colour of a picture with transparency.
	m := image.NewNRGBA(image.Rect(0, 0, 4, 2))
	for x := range 4 {
		for y := range 2 {
			if x%2 == 0 {
				m.SetNRGBA(x, y, color.NRGBA{255, 255, 255, 255})
			} else {
				m.SetNRGBA(x, y, color.NRGBA{0, 0, 0, 255})
			}
		}
	}
	got := scale(m, 2, 1, true)
	if p := got.Pix[:4]; p[0] < 126 || p[0] > 129 || p[3] != 255 {
		t.Errorf("grey: %v", p)
	}
	c := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	c.SetNRGBA(0, 0, color.NRGBA{255, 0, 0, 255})
	c.SetNRGBA(1, 0, color.NRGBA{0, 255, 0, 0})
	got = scale(c, 1, 1, false)
	if p := got.Pix[:4]; p[0] != 255 || p[1] != 0 || p[3] < 126 || p[3] > 129 {
		t.Errorf("half-transparent red: %v", p)
	}
}
