package pipeline

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"os"
	"regexp"
	"slices"
	"strings"

	gv "github.com/davidbyttow/govips/v2/vips"
	tvips "github.com/libops/triplet/internal/vips"
)

const (
	maxXMPBytes = 1 << 20
	maxXMPDepth = 32
	// libvips loads images with other Exif sizes, but can't save them.
	minExifBytes = 4
	maxExifBytes = 8 << 20
	rdfNS        = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	xmpTIFFNS    = "http://ns.adobe.com/tiff/1.0/"
)

// Orientation returns the source's orientation (1–8), or 1, read like
// Cantaloupe does: the TIFF/Exif Orientation tag, else XMP tiff:Orientation.
// path is consulted only for a TIFF with an XMP orientation, since libvips
// reports a missing TIFF tag as 1.
func Orientation(img *gv.ImageRef, path string) int {
	o := img.Orientation() // 0 when the source has none
	isTIFF := img.Format() == gv.ImageTypeTIFF
	if o > 8 || (o == 1 && !isTIFF) {
		return 1
	}
	if o > 1 {
		return o
	}
	v, _, _ := xmpOrientation(BlobPrefix(img, "xmp-data", maxXMPBytes))
	if v == 0 || (isTIFF && tiffHasOrientationTag(path)) {
		return 1
	}
	return v
}

// DisplaySize returns the size of img once its orientation is applied.
func DisplaySize(img *gv.ImageRef, path string) (int, int) {
	return displaySize(img.Width(), img.Height(), Orientation(img, path))
}

func displaySize(w, h, orientation int) (int, int) {
	if orientation >= 5 {
		return h, w
	}
	return w, h
}

// xmlAttrValue matches the quoted attribute values of a well-formed start tag.
var xmlAttrValue = regexp.MustCompile(`=\s*("[^"]*"|'[^']*')`)

// xmpOrientation returns the tiff:Orientation of an XMP packet, given as an
// attribute or an element, and the byte range of its value; 0 when it has none.
func xmpOrientation(xmp []byte) (value, start, end int) {
	if !bytes.Contains(xmp, []byte("Orientation")) {
		return 0, 0, 0
	}
	dec := xml.NewDecoder(bytes.NewReader(xmp))
	// Depths of the current element, rdf:RDF and an open tiff:Orientation.
	var depth, rdf, open int
	var text []byte
	for {
		at := int(dec.InputOffset())
		tok, err := dec.Token()
		if err != nil {
			return 0, 0, 0
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxXMPDepth {
				return 0, 0, 0
			}
			if rdf == 0 && t.Name == (xml.Name{Space: rdfNS, Local: "RDF"}) {
				rdf = depth
			}
			// Deeper ones describe something else, such as an ingredient in xmpMM:Pantry.
			if rdf == 0 || depth <= rdf+1 {
				i := slices.IndexFunc(t.Attr, func(a xml.Attr) bool { return isXMPOrientation(a.Name) })
				if i >= 0 {
					// The decoder keeps the attributes in order but not their offsets.
					m := xmlAttrValue.FindAllSubmatchIndex(xmp[at:dec.InputOffset()], -1)
					if v := parseOrientation(t.Attr[i].Value); v != 0 && i < len(m) {
						return v, at + m[i][2] + 1, at + m[i][3] - 1
					}
				}
			}
			if isXMPOrientation(t.Name) && (rdf == 0 || depth <= rdf+2) {
				open, text, start = depth, nil, int(dec.InputOffset())
			}
		case xml.CharData:
			if open != 0 && depth == open {
				text = append(text, t...)
			}
		case xml.EndElement:
			if depth == open {
				if v := parseOrientation(string(text)); v != 0 {
					return v, start, at
				}
				open = 0
			}
			depth--
		}
	}
}

func isXMPOrientation(n xml.Name) bool {
	return n.Space == xmpTIFFNS && n.Local == "Orientation"
}

func parseOrientation(s string) int {
	if s = strings.TrimSpace(s); len(s) == 1 && s[0] >= '1' && s[0] <= '8' {
		return int(s[0] - '0')
	}
	return 0
}

// tiffHasOrientationTag reports whether IFD 0 of a classic or BigTIFF file has
// an Orientation tag. Unreadable files count as having one, so libvips' value
// stands.
func tiffHasOrientationTag(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	var head [16]byte
	if _, err := f.ReadAt(head[:], 0); err != nil {
		return true
	}
	var order binary.ByteOrder
	switch string(head[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return true
	}
	countSize, entrySize := int64(2), int64(12)
	var ifd int64
	switch order.Uint16(head[2:4]) {
	case 42:
		ifd = int64(order.Uint32(head[4:8]))
	case 43:
		countSize, entrySize = 8, 20
		ifd = int64(order.Uint64(head[8:16]))
	default:
		return true
	}
	var c [8]byte
	if ifd < 8 || ifd > 1<<40 {
		return true
	}
	if _, err := f.ReadAt(c[:countSize], ifd); err != nil {
		return true
	}
	var n int64
	if countSize == 2 {
		n = int64(order.Uint16(c[:2]))
	} else {
		n = int64(order.Uint64(c[:8]))
	}
	if n < 0 || n > 4096 {
		return true
	}
	entries := make([]byte, n*entrySize)
	if _, err := f.ReadAt(entries, ifd+countSize); err != nil {
		return true
	}
	for i := int64(0); i < n; i++ {
		if order.Uint16(entries[i*entrySize:]) == 0x0112 {
			return true
		}
	}
	return false
}

// storedRegion maps a region of the displayed image (orientation applied) to
// the stored pixels of a w×h source.
func storedRegion(orientation, w, h, left, top, rw, rh int) (int, int, int, int) {
	switch orientation {
	case 2:
		return w - left - rw, top, rw, rh
	case 3:
		return w - left - rw, h - top - rh, rw, rh
	case 4:
		return left, h - top - rh, rw, rh
	case 5:
		return top, left, rh, rw
	case 6:
		return top, h - left - rw, rh, rw
	case 7:
		return w - top - rh, h - left - rw, rh, rw
	case 8:
		return w - top - rh, left, rh, rw
	default:
		return left, top, rw, rh
	}
}

// applyOrientation turns img upright.
func applyOrientation(img *gv.ImageRef, orientation int) error {
	if img.Orientation() != orientation { // it came from XMP
		if err := img.SetOrientation(orientation); err != nil {
			return tvips.Wrap("govips set orientation", err)
		}
	}
	return tvips.Wrap("govips autorotate", img.AutoRotate())
}

// cleanMetadata makes the metadata of the upright img fit for a derivative; keep
// is whether that has any. libvips itself sets the Exif orientation to 1 on save.
func cleanMetadata(img *gv.ImageRef, turned, keep bool) error {
	var orientation, start, end int
	if keep {
		orientation, start, end = xmpOrientation(BlobPrefix(img, "xmp-data", maxXMPBytes))
	}
	oldThumbnail := turned && keep // still turned as stored
	// Even a save that strips metadata can fail on these.
	exifSize := blobSize(img, "exif-data")
	badExif := exifSize >= 0 && (exifSize < minExifBytes || exifSize > maxExifBytes)
	if !oldThumbnail && !badExif && orientation <= 1 {
		return nil
	}
	// A private copy: libvips' operation cache may share img with other requests.
	if err := img.RemoveOrientation(); err != nil {
		return tvips.Wrap("govips remove orientation", err)
	}
	if oldThumbnail {
		removeField(img, "jpeg-thumbnail-data")
	}
	if badExif {
		removeField(img, "exif-data")
	}
	if orientation > 1 {
		return replaceInBlob(img, "xmp-data", start, end, '1')
	}
	return nil
}
