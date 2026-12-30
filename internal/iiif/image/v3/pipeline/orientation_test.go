package pipeline

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gv "github.com/davidbyttow/govips/v2/vips"
	"github.com/libops/triplet/internal/storage"
)

// blockColors is a 3×2 grid of distinct colours: no flip or rotation maps it
// onto itself, so each orientation gives a different stored image.
var blockColors = [2][3]color.RGBA{
	{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}},
	{{255, 255, 0, 255}, {0, 255, 255, 255}, {255, 0, 255, 255}},
}

const block = 32

// displayToStored is the Exif definition of orientations 1–8: the stored
// pixel shown at displayed (x, y) of a w×h stored image.
func displayToStored(orientation, w, h, x, y int) (int, int) {
	switch orientation {
	case 2:
		return w - 1 - x, y
	case 3:
		return w - 1 - x, h - 1 - y
	case 4:
		return x, h - 1 - y
	case 5:
		return y, x
	case 6:
		return y, h - 1 - x
	case 7:
		return w - 1 - y, h - 1 - x
	case 8:
		return w - 1 - y, x
	default:
		return x, y
	}
}

// writeOrientedJPEG stores the block grid (blocks of size px) so that it
// displays upright with the given Exif orientation, in the given byte order.
func writeOrientedJPEG(t *testing.T, path string, orientation int, order binary.ByteOrder, size int) {
	t.Helper()
	dw, dh := 3*size, 2*size
	w, h := dw, dh
	if orientation >= 5 {
		w, h = dh, dw
	}
	stored := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			sx, sy := displayToStored(orientation, w, h, x, y)
			stored.Set(sx, sy, blockColors[y/size][x/size])
		}
	}
	var enc bytes.Buffer
	if err := jpeg.Encode(&enc, stored, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, withExifOrientation(enc.Bytes(), orientation, order), 0o600); err != nil {
		t.Fatal(err)
	}
}

// withExifOrientation inserts an APP1 Exif segment holding only an
// Orientation entry (SHORT) after the JPEG's SOI marker.
func withExifOrientation(jpg []byte, orientation int, order binary.ByteOrder) []byte {
	return withExif(jpg, orientation, order, 3)
}

// withExif is withExifOrientation with the entry's TIFF type: 3 SHORT, 4 LONG.
func withExif(jpg []byte, orientation int, order binary.ByteOrder, typ uint16) []byte {
	tiff := make([]byte, 26)
	if order == binary.BigEndian {
		copy(tiff, "MM")
	} else {
		copy(tiff, "II")
	}
	order.PutUint16(tiff[2:], 42)
	order.PutUint32(tiff[4:], 8)
	order.PutUint16(tiff[8:], 1)
	order.PutUint16(tiff[10:], 0x0112)
	order.PutUint16(tiff[12:], typ)
	order.PutUint32(tiff[14:], 1)
	if typ == 4 {
		order.PutUint32(tiff[18:], uint32(orientation))
	} else {
		order.PutUint16(tiff[18:], uint16(orientation))
	}
	return withAPP1(jpg, append([]byte("Exif\x00\x00"), tiff...))
}

// withXMP inserts an APP1 XMP segment after the JPEG's SOI marker.
func withXMP(jpg []byte, packet string) []byte {
	return withAPP1(jpg, append([]byte("http://ns.adobe.com/xap/1.0/\x00"), packet...))
}

func withAPP1(jpg, payload []byte) []byte {
	seg := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(seg[2:], uint16(len(payload)+2))
	out := append([]byte(nil), jpg[:2]...)
	out = append(out, seg...)
	out = append(out, payload...)
	return append(out, jpg[2:]...)
}

// storedGridJPEG is the block grid stored for the given orientation, without
// any metadata.
func storedGridJPEG(t *testing.T, orientation int) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "grid.jpg")
	writeOrientedJPEG(t, path, orientation, binary.BigEndian, block)
	img, err := gv.LoadImageFromFile(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	out, _, err := img.ExportJpeg(&gv.JpegExportParams{Quality: 95, StripMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// xmpPacket gives tiff:Orientation as an attribute or as an element.
func xmpPacket(orientation int, element bool) string {
	desc := fmt.Sprintf(`<rdf:Description rdf:about="" xmlns:tiff="http://ns.adobe.com/tiff/1.0/" tiff:Orientation="%d"/>`, orientation)
	if element {
		desc = fmt.Sprintf(`<rdf:Description rdf:about="" xmlns:tiff="http://ns.adobe.com/tiff/1.0/"><tiff:Orientation>%d</tiff:Orientation></rdf:Description>`, orientation)
	}
	return `<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` + desc + `</rdf:RDF></x:xmpmeta>`
}

// orientedRegions are requests on the displayed 96×64 grid, with the output
// size and the grid block (row, column) at the output's top left.
var orientedRegions = []struct {
	region       string
	wantW, wantH int
	row, col     int
}{
	{"full", 96, 64, 0, 0},
	{"32,0,64,64", 64, 64, 0, 1},
	{"64,32,32,32", 32, 32, 1, 2},
	{"pct:0,50,100,50", 96, 32, 1, 0},
}

func TestTransformAppliesExifOrientation(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		for o := 1; o <= 8; o++ {
			name := fmt.Sprintf("o%d-%s.jpg", o, order)
			writeOrientedJPEG(t, filepath.Join(root, name), o, order, block)
			checkOrientedBlocks(t, p, name)
		}
	}
}

// PNG and WebP keep the orientation in their Exif chunk, TIFF in its
// Orientation tag, which libvips reads into the "orientation" field.
func TestTransformAppliesOrientationOfPNGWebPAndTIFF(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, o := range []int{2, 3, 6, 7, 8} {
		jpg := filepath.Join(root, fmt.Sprintf("o%d.jpg", o))
		writeOrientedJPEG(t, jpg, o, binary.BigEndian, block)
		img, err := gv.LoadImageFromFile(jpg, nil)
		if err != nil {
			t.Fatal(err)
		}
		png := gv.NewPngExportParams()
		webp := gv.NewWebpExportParams()
		webp.Lossless = true
		if err := img.SetOrientation(o); err != nil {
			t.Fatal(err)
		}
		for ext, export := range map[string]func() ([]byte, *gv.ImageMetadata, error){
			"png":  func() ([]byte, *gv.ImageMetadata, error) { return img.ExportPng(png) },
			"webp": func() ([]byte, *gv.ImageMetadata, error) { return img.ExportWebp(webp) },
			"tif":  func() ([]byte, *gv.ImageMetadata, error) { return img.ExportTiff(gv.NewTiffExportParams()) },
		} {
			name := fmt.Sprintf("o%d.%s", o, ext)
			out, _, err := export()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if err := os.WriteFile(filepath.Join(root, name), out, 0o600); err != nil {
				t.Fatal(err)
			}
			checkOrientedBlocks(t, p, name)
		}
		img.Close()
	}
}

func checkOrientedBlocks(t *testing.T, p *Pipeline, name string) {
	t.Helper()
	for _, tc := range orientedRegions {
		var buf bytes.Buffer
		res, err := p.Transform(context.Background(), mustParseImageRequest(t, name+"/"+tc.region+"/max/0/default.png"), &buf)
		if err != nil {
			t.Fatalf("%s %s: %v", name, tc.region, err)
		}
		if res.Width != tc.wantW || res.Height != tc.wantH {
			t.Fatalf("%s %s: size %dx%d, want %dx%d", name, tc.region, res.Width, res.Height, tc.wantW, tc.wantH)
		}
		img := decodePNG(t, buf.Bytes())
		for by := 0; by*block < tc.wantH; by++ {
			for bx := 0; bx*block < tc.wantW; bx++ {
				got := img.At(bx*block+block/2, by*block+block/2)
				if want := blockColors[tc.row+by][tc.col+bx]; !closeColor(got, want) {
					t.Fatalf("%s %s: block (%d,%d) = %v, want %v", name, tc.region, bx, by, got, want)
				}
			}
		}
	}
}

// A requested rotation or mirror turns the upright image, not the stored one.
func TestTransformRotatesOrientedJPEG(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for o := 1; o <= 8; o++ {
		name := fmt.Sprintf("o%d.jpg", o)
		writeOrientedJPEG(t, filepath.Join(root, name), o, binary.BigEndian, block)
		for _, tc := range []struct {
			rotation     string
			wantW, wantH int
			// shown gives the grid block (row, column) at output block (x, y).
			shown func(x, y int) (int, int)
		}{
			{"90", 64, 96, func(x, y int) (int, int) { return 1 - x, y }},
			{"180", 96, 64, func(x, y int) (int, int) { return 1 - y, 2 - x }},
			{"!0", 96, 64, func(x, y int) (int, int) { return y, 2 - x }},
		} {
			var buf bytes.Buffer
			res, err := p.Transform(context.Background(), mustParseImageRequest(t, name+"/full/max/"+tc.rotation+"/default.png"), &buf)
			if err != nil {
				t.Fatalf("%s %s: %v", name, tc.rotation, err)
			}
			if res.Width != tc.wantW || res.Height != tc.wantH {
				t.Fatalf("%s %s: size %dx%d, want %dx%d", name, tc.rotation, res.Width, res.Height, tc.wantW, tc.wantH)
			}
			img := decodePNG(t, buf.Bytes())
			for by := 0; by*block < tc.wantH; by++ {
				for bx := 0; bx*block < tc.wantW; bx++ {
					row, col := tc.shown(bx, by)
					if got, want := img.At(bx*block+block/2, by*block+block/2), blockColors[row][col]; !closeColor(got, want) {
						t.Fatalf("%s %s: block (%d,%d) = %v, want %v", name, tc.rotation, bx, by, got, want)
					}
				}
			}
		}
	}
}

func TestTransformMarksOrientedJPEGUpright(t *testing.T) {
	root := t.TempDir()
	writeOrientedJPEG(t, filepath.Join(root, "o6.jpg"), 6, binary.BigEndian, block)
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := New(op, Limits{}).Transform(context.Background(), mustParseImageRequest(t, "o6.jpg/0,0,64,64/max/0/default.jpg"), &buf); err != nil {
		t.Fatal(err)
	}
	out, err := gv.NewImageFromBuffer(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if got := out.Orientation(); got != 1 {
		t.Fatalf("derivative Exif orientation = %d, want 1 (0 is none)", got)
	}
}

// Some files store the orientation as a LONG (Cantaloupe #548).
func TestTransformAppliesLongExifOrientation(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian} {
		for _, o := range []int{3, 6, 8} {
			name := fmt.Sprintf("long%d-%s.jpg", o, order)
			if err := os.WriteFile(filepath.Join(root, name), withExif(storedGridJPEG(t, o), o, order, 4), 0o600); err != nil {
				t.Fatal(err)
			}
			checkOrientedBlocks(t, p, name)
			out := derivative(t, p, name)
			if got := out.Orientation(); got != 1 {
				t.Fatalf("%s: derivative Exif orientation = %d, want 1 (0 is none)", name, got)
			}
			out.Close()
		}
	}
}

// Without an Exif orientation, XMP tiff:Orientation applies, as in Cantaloupe;
// the derivative's XMP then says 1.
func TestTransformAppliesXMPOrientation(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, o := range []int{3, 6, 7} {
		for _, element := range []bool{false, true} {
			name := fmt.Sprintf("xmp%d-%t.jpg", o, element)
			if err := os.WriteFile(filepath.Join(root, name), withXMP(storedGridJPEG(t, o), xmpPacket(o, element)), 0o600); err != nil {
				t.Fatal(err)
			}
			checkOrientedBlocks(t, p, name)
			out := derivative(t, p, name)
			if got, want := string(out.GetBlob("xmp-data")), xmpPacket(1, element); got != want {
				t.Fatalf("%s: derivative XMP = %s, want %s", name, got, want)
			}
			out.Close()
		}
	}
}

// Exif is the authority when both are present (MWG); a stale XMP value is ignored.
func TestTransformPrefersExifOverXMP(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	jpg := withXMP(withExifOrientation(storedGridJPEG(t, 1), 1, binary.BigEndian), xmpPacket(6, false))
	if err := os.WriteFile(filepath.Join(root, "both.jpg"), jpg, 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	checkOrientedBlocks(t, p, "both.jpg")
	checkXMPSaysUpright(t, p, "both.jpg")
}

// checkXMPSaysUpright checks a derivative of a source with xmpPacket(o, false).
func checkXMPSaysUpright(t *testing.T, p *Pipeline, name string) {
	t.Helper()
	out := derivative(t, p, name)
	defer out.Close()
	if got, want := string(out.GetBlob("xmp-data")), xmpPacket(1, false); got != want {
		t.Fatalf("%s: derivative XMP = %s, want %s", name, got, want)
	}
}

// libvips loads these sources but can't save their Exif block.
func TestTransformDropsUnusableExif(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	img, err := gv.NewImageFromBuffer(storedGridJPEG(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	webp, _, err := img.ExportWebp(&gv.WebpExportParams{Lossless: true, StripMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	png, _, err := img.ExportPng(&gv.PngExportParams{StripMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"short.webp": withWebPExif(webp, 3*block, 2*block, []byte("abc")),
		"huge.png":   withPNGExif(png, append([]byte("II*\x00\x08\x00\x00\x00"), make([]byte, maxExifBytes)...)),
	} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"preserve", "normalize", "none"} {
			p := New(op, Limits{}, Options{ColorManagement: mode})
			checkOrientedBlocks(t, p, name)
			for _, format := range []string{"jpg", "png", "webp", "tif", "gif", "jp2", "pdf"} {
				if _, err := p.Transform(context.Background(), mustParseImageRequest(t, name+"/full/max/0/default."+format), io.Discard); err != nil {
					t.Errorf("%s, %s to %s: %v", mode, name, format, err)
				}
			}
		}
	}
}

func TestReplaceInBlob(t *testing.T) {
	img, err := gv.NewImageFromBuffer(withXMP(storedGridJPEG(t, 1), "before  6  after"))
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if err := replaceInBlob(img, "xmp-data", 6, 11, '1'); err != nil {
		t.Fatal(err)
	}
	if got := string(img.GetBlob("xmp-data")); got != "before1after" {
		t.Fatalf("blob = %q", got)
	}
	if err := replaceInBlob(img, "xmp-data", 6, 100, '1'); err == nil {
		t.Fatal("a range beyond the end should fail")
	}
	if err := replaceInBlob(img, "no-such-blob", 0, 1, '1'); err == nil {
		t.Fatal("a missing blob should fail")
	}
}

// withWebPExif adds an EXIF chunk to a w×h WebP that has only image chunks.
func withWebPExif(webp []byte, w, h int, exif []byte) []byte {
	chunk := func(id string, data []byte) []byte {
		c := append(binary.LittleEndian.AppendUint32([]byte(id), uint32(len(data))), data...)
		return append(c, make([]byte, len(data)%2)...)
	}
	vp8x := make([]byte, 10)
	vp8x[0] = 1 << 3 // has Exif
	vp8x[4], vp8x[7] = byte(w-1), byte(h-1)
	body := slices.Concat([]byte("WEBP"), chunk("VP8X", vp8x), webp[12:], chunk("EXIF", exif))
	return append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
}

// withPNGExif inserts an eXIf chunk after the header.
func withPNGExif(png, exif []byte) []byte {
	const afterIHDR = 8 + 25
	chunk := binary.BigEndian.AppendUint32(nil, uint32(len(exif)))
	chunk = append(append(chunk, "eXIf"...), exif...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(chunk[4:]))
	return slices.Concat(png[:afterIHDR], chunk, png[afterIHDR:])
}

// libvips reports a missing TIFF Orientation tag as 1, so for TIFF the XMP
// value applies only when the file has no Orientation tag.
func TestTransformAppliesXMPOrientationOfTIFF(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, tc := range []struct {
		name     string
		stored   int
		keepTag  bool
		xmpValue int
	}{
		{"xmp-only.tif", 6, false, 6},
		{"tag-and-xmp.tif", 1, true, 6},
	} {
		img, err := gv.NewImageFromBuffer(withXMP(storedGridJPEG(t, tc.stored), xmpPacket(tc.xmpValue, false)))
		if err != nil {
			t.Fatal(err)
		}
		tif, _, err := img.ExportTiff(gv.NewTiffExportParams())
		img.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !tc.keepTag {
			tif = renameTIFFTag(t, tif, 0x0112, 0x0114)
		}
		path := filepath.Join(root, tc.name)
		if err := os.WriteFile(path, tif, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := tiffHasOrientationTag(path); got != tc.keepTag {
			t.Fatalf("%s: tiffHasOrientationTag = %t", tc.name, got)
		}
		checkOrientedBlocks(t, p, tc.name)
		checkXMPSaysUpright(t, p, tc.name)
	}
}

// renameTIFFTag changes a tag number in IFD 0 of a little- or big-endian
// classic TIFF; to keeps the entries sorted when it lies between from's
// neighbours.
func renameTIFFTag(t *testing.T, tif []byte, from, to uint16) []byte {
	t.Helper()
	order := binary.ByteOrder(binary.LittleEndian)
	if string(tif[:2]) == "MM" {
		order = binary.BigEndian
	}
	out := append([]byte(nil), tif...)
	ifd := int(order.Uint32(out[4:8]))
	for i := 0; i < int(order.Uint16(out[ifd:])); i++ {
		if e := ifd + 2 + 12*i; order.Uint16(out[e:]) == from {
			order.PutUint16(out[e:], to)
			return out
		}
	}
	t.Fatalf("tag %d not in IFD 0", from)
	return nil
}

// derivative renders a full/max JPEG of name and loads it.
func derivative(t *testing.T, p *Pipeline, name string) *gv.ImageRef {
	t.Helper()
	var buf bytes.Buffer
	if _, err := p.Transform(context.Background(), mustParseImageRequest(t, name+"/full/max/0/default.jpg"), &buf); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	out, err := gv.NewImageFromBuffer(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Full-region requests load sequentially, which can't feed a rotation of a
// source taller than libvips' sequential buffer.
func TestTransformFullRegionOfLargeOrientedJPEG(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, o := range []int{3, 6} {
		name := fmt.Sprintf("o%d.jpg", o)
		writeOrientedJPEG(t, filepath.Join(root, name), o, binary.BigEndian, 800)
		out, err := os.Create(filepath.Join(t.TempDir(), "out.jpg"))
		if err != nil {
			t.Fatal(err)
		}
		res, err := p.Transform(context.Background(), mustParseImageRequest(t, name+"/full/max/0/default.jpg"), out)
		_ = out.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Width != 2400 || res.Height != 1600 {
			t.Fatalf("%s: size %dx%d, want 2400x1600", name, res.Width, res.Height)
		}
	}
}

func TestStoredRegionMatchesDisplayToStored(t *testing.T) {
	const w, h = 7, 5
	for o := 1; o <= 8; o++ {
		dw, dh := w, h
		if o >= 5 {
			dw, dh = h, w
		}
		left, top, rw, rh := 1, 2, 2, 3
		sl, st, sw, sh := storedRegion(o, w, h, left, top, rw, rh)
		for y := top; y < top+rh; y++ {
			for x := left; x < left+rw; x++ {
				sx, sy := displayToStored(o, w, h, x, y)
				if sx < sl || sx >= sl+sw || sy < st || sy >= st+sh {
					t.Fatalf("orientation %d (%dx%d shown): displayed (%d,%d) is stored (%d,%d), outside %d,%d,%d,%d", o, dw, dh, x, y, sx, sy, sl, st, sw, sh)
				}
			}
		}
		if sw*sh != rw*rh {
			t.Fatalf("orientation %d: stored region %dx%d for a %dx%d region", o, sw, sh, rw, rh)
		}
	}
}

// A damaged Exif block must not stop the image from being served.
func TestTransformIgnoresMalformedExif(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for i, exif := range []string{"Exif\x00\x00", "Exif\x00\x00MM\x00\x2a\xff\xff\xff\xff", "Exif\x00\x00XX\x00\x2a\x00\x00\x00\x08"} {
		name := fmt.Sprintf("bad%d.jpg", i)
		if err := os.WriteFile(filepath.Join(root, name), withAPP1(storedGridJPEG(t, 1), []byte(exif)), 0o600); err != nil {
			t.Fatal(err)
		}
		checkOrientedBlocks(t, p, name)
	}
}

// libvips rewrites the Exif block when it saves; under preserve the other
// fields have to survive that.
func TestTransformKeepsOtherExifFields(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	src, err := gv.NewImageFromBuffer(storedGridJPEG(t, 6))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	if err := src.SetOrientation(6); err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{
		"exif-ifd0-Copyright":        "© Example Museum",
		"exif-ifd0-Artist":           "A. Photographer",
		"exif-ifd2-DateTimeOriginal": "2026:10:13 12:00:00",
		"exif-ifd2-ExposureTime":     "1/125",
	}
	for k, v := range fields {
		src.SetString(k, v)
	}
	jpg, _, err := src.ExportJpeg(&gv.JpegExportParams{Quality: 95})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "fields.jpg"), jpg, 0o600); err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	checkOrientedBlocks(t, p, "fields.jpg")
	in, err := gv.NewImageFromBuffer(jpg)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out := derivative(t, p, "fields.jpg")
	defer out.Close()
	for k, v := range fields {
		if got := out.GetString(k); got != in.GetString(k) || got == "" {
			t.Errorf("%s = %q, source has %q (set to %q)", k, got, in.GetString(k), v)
		}
	}
}

// withExifThumbnail inserts an Exif segment with an orientation and a thumbnail.
func withExifThumbnail(jpg []byte, orientation int, thumbnail []byte) []byte {
	b := []byte("Exif\x00\x00II*\x00\x08\x00\x00\x00")
	const ifd1 = 8 + 2 + 12 + 4
	const data = ifd1 + 2 + 3*12 + 4
	for _, v := range []any{
		uint16(1), uint16(0x0112), uint16(3), uint32(1), uint32(orientation), uint32(ifd1),
		uint16(3), uint16(0x0103), uint16(3), uint32(1), uint32(6), // JPEG compression
		uint16(0x0201), uint16(4), uint32(1), uint32(data),
		uint16(0x0202), uint16(4), uint32(1), uint32(len(thumbnail)), uint32(0),
	} {
		b, _ = binary.Append(b, binary.LittleEndian, v)
	}
	return withAPP1(jpg, append(b, thumbnail...))
}

// The thumbnail isn't turned with the image, so a turned derivative has none.
func TestTransformDropsThumbnailOfTurnedJPEG(t *testing.T) {
	root := t.TempDir()
	op, err := storage.NewFileOpener(root)
	if err != nil {
		t.Fatal(err)
	}
	p := New(op, Limits{})
	for _, o := range []int{1, 6} {
		jpg := withExifThumbnail(storedGridJPEG(t, o), o, storedGridJPEG(t, o))
		name := fmt.Sprintf("thumb%d.jpg", o)
		if err := os.WriteFile(filepath.Join(root, name), jpg, 0o600); err != nil {
			t.Fatal(err)
		}
		checkOrientedBlocks(t, p, name)
		out := derivative(t, p, name)
		if got, want := len(out.GetBlob("jpeg-thumbnail-data")) > 0, o == 1; got != want {
			t.Errorf("orientation %d: derivative has a thumbnail = %t, want %t", o, got, want)
		}
		out.Close()
	}
}

func TestTIFFHasOrientationTagRejectsHugeCount(t *testing.T) {
	big := make([]byte, 64)
	copy(big, "II+\x00\x08\x00\x00\x00\x10")
	binary.LittleEndian.PutUint64(big[16:], math.MaxUint64)
	path := filepath.Join(t.TempDir(), "big.tif")
	if err := os.WriteFile(path, big, 0o600); err != nil {
		t.Fatal(err)
	}
	if !tiffHasOrientationTag(path) {
		t.Fatal("an unreadable directory should count as having the tag")
	}
}

func TestXMPOrientation(t *testing.T) {
	const (
		tiffNS = `xmlns:tiff="http://ns.adobe.com/tiff/1.0/"`
		own    = `<tiff:Orientation ` + tiffNS + `>6</tiff:Orientation>`
	)
	inRDF := func(s string) string {
		return `<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` + s + `</rdf:RDF>`
	}
	for _, tc := range []struct {
		name string
		xmp  string
		want int
		// upright is the packet with the orientation set to 1.
		upright string
	}{
		{"attribute", xmpPacket(6, false), 6, xmpPacket(1, false)},
		{"element", xmpPacket(8, true), 8, xmpPacket(1, true)},
		{"namespace declared on the element", own, 6, `<tiff:Orientation ` + tiffNS + `>1</tiff:Orientation>`},
		{"commented-out value first", inRDF(`<rdf:Description ` + tiffNS + `><!-- <tiff:Orientation>3</tiff:Orientation> --><tiff:Orientation>6</tiff:Orientation></rdf:Description>`), 6,
			inRDF(`<rdf:Description ` + tiffNS + `><!-- <tiff:Orientation>3</tiff:Orientation> --><tiff:Orientation>1</tiff:Orientation></rdf:Description>`)},
		{"only commented out", inRDF(`<rdf:Description ` + tiffNS + `><!-- <tiff:Orientation>3</tiff:Orientation> --></rdf:Description>`), 0, ""},
		{"other prefix", `<a xmlns:t="http://ns.adobe.com/tiff/1.0/" t:Orientation="3"/>`, 3, `<a xmlns:t="http://ns.adobe.com/tiff/1.0/" t:Orientation="1"/>`},
		{"default namespace", `<Orientation xmlns="http://ns.adobe.com/tiff/1.0/">5</Orientation>`, 5, `<Orientation xmlns="http://ns.adobe.com/tiff/1.0/">1</Orientation>`},
		{"spaces", `<x xmlns:t='http://ns.adobe.com/tiff/1.0/'><t:Orientation> 5 </t:Orientation></x>`, 5, `<x xmlns:t='http://ns.adobe.com/tiff/1.0/'><t:Orientation>1</t:Orientation></x>`},
		{"attribute after misleading ones", `<a b="tiff:Orientation='3'" ` + tiffNS + ` c = '="4"' tiff:Orientation = '7'/>`, 7, `<a b="tiff:Orientation='3'" ` + tiffNS + ` c = '="4"' tiff:Orientation = '1'/>`},
		{"character reference and CDATA", `<x ` + tiffNS + `><tiff:Orientation>&#x20;<![CDATA[8]]></tiff:Orientation></x>`, 8, `<x ` + tiffNS + `><tiff:Orientation>1</tiff:Orientation></x>`},
		{"ingredient before the image", inRDF(`<rdf:Description xmlns:p="http://example.com/p/"><p:Pantry><rdf:Bag><rdf:li><rdf:Description ` + tiffNS + ` tiff:Orientation="3"/></rdf:li></rdf:Bag></p:Pantry></rdf:Description><rdf:Description>` + own + `</rdf:Description>`), 6,
			inRDF(`<rdf:Description xmlns:p="http://example.com/p/"><p:Pantry><rdf:Bag><rdf:li><rdf:Description ` + tiffNS + ` tiff:Orientation="3"/></rdf:li></rdf:Bag></p:Pantry></rdf:Description><rdf:Description><tiff:Orientation ` + tiffNS + `>1</tiff:Orientation></rdf:Description>`)},
		{"prefix bound to another namespace", `<a xmlns:tiff="http://example.com/tiff/" tiff:Orientation="6"/>`, 0, ""},
		{"unbound prefix", `<a tiff:Orientation="6"/>`, 0, ""},
		{"similar name", `<a ` + tiffNS + ` tiff:OrientationX="6"/>`, 0, ""},
		{"out of range", `<a ` + tiffNS + ` tiff:Orientation="9"/>`, 0, ""},
		{"empty element", `<x ` + tiffNS + `><tiff:Orientation/></x>`, 0, ""},
		{"beyond depth limit", strings.Repeat("<a>", 40) + own + strings.Repeat("</a>", 40), 0, ""},
		{"not XML", "Orientation \x00\x01", 0, ""},
		{"none", "", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, start, end := xmpOrientation([]byte(tc.xmp))
			if v != tc.want {
				t.Fatalf("xmpOrientation = %d, want %d", v, tc.want)
			}
			if v == 0 {
				return
			}
			if got := tc.xmp[:start] + "1" + tc.xmp[end:]; got != tc.upright {
				t.Fatalf("upright packet = %s\nwant %s", got, tc.upright)
			}
		})
	}
}

func FuzzXMPOrientation(f *testing.F) {
	f.Add([]byte(xmpPacket(6, false)))
	f.Add([]byte(xmpPacket(8, true)))
	f.Add([]byte(`<a b="='" xmlns:t='http://ns.adobe.com/tiff/1.0/'><t:Orientation>&#x20;<!-- 3 --><![CDATA[8]]></t:Orientation></a>`))
	f.Fuzz(func(t *testing.T, xmp []byte) {
		v, start, end := xmpOrientation(xmp)
		if v == 0 {
			return
		}
		upright := string(xmp[:start]) + "1" + string(xmp[end:])
		if got, _, _ := xmpOrientation([]byte(upright)); got != 1 {
			t.Fatalf("%q has orientation %d, but %q has %d", xmp, v, upright, got)
		}
	})
}

func closeColor(got color.Color, want color.RGBA) bool {
	r, g, b, _ := got.RGBA()
	near := func(v uint32, w uint8) bool { d := int(v>>8) - int(w); return d > -40 && d < 40 }
	return near(r, want.R) && near(g, want.G) && near(b, want.B)
}
