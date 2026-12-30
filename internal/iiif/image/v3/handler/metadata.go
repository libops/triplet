package handler

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"io"
	"math"
	"os"
	"slices"
	"strconv"

	gv "github.com/davidbyttow/govips/v2/vips"
	"github.com/libops/triplet/internal/iiif/image/v3/types"
)

const (
	maxXMPBytes = 1 << 20
	maxXMPDepth = 32
	rdfNS       = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	xmpRightsNS = "http://ns.adobe.com/xap/1.0/rights/"
)

// mmPerPixel returns the pixel size the file declares, or 0 when it declares
// none. libvips sets resolution-unit only when the file has one, unlike
// xres/yres, which default to 1 pixel/mm (72 dpi for PNG), so PNG is read directly.
func mmPerPixel(img *gv.ImageRef, path string) float64 {
	if img.Format() == gv.ImageTypePNG {
		return pixelSize(pngPixelsPerMM(path))
	}
	// Reading a missing field would leave a message in libvips' error buffer.
	if !slices.Contains(img.GetFields(), "resolution-unit") {
		return 0
	}
	if unit := img.GetString("resolution-unit"); unit != "in" && unit != "cm" {
		return 0
	}
	return pixelSize(img.ResX(), img.ResY())
}

// pixelSize converts pixels per mm to mm per pixel, or 0 when they are not a
// usable square resolution.
func pixelSize(xres, yres float64) float64 {
	// Square pixels can differ slightly, because each axis is rounded on its own.
	if !(xres > 0) || !(yres > 0) || math.Abs(xres-yres) > 0.001*xres {
		return 0
	}
	scale := 1 / xres
	if !(scale > 0) || math.IsInf(scale, 0) {
		return 0
	}
	// libvips derives xres in float32; 7 digits drop that noise (400 dpi is 0.0635).
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(scale, 'g', 7, 64), 64)
	if err != nil {
		return 0
	}
	return rounded
}

// pngPixelsPerMM returns the pHYs resolution of a PNG, or 0, 0 when it has none
// or its unit is unknown.
func pngPixelsPerMM(path string) (float64, float64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	r := bufio.NewReader(f)
	var sig [8]byte
	if _, err := io.ReadFull(r, sig[:]); err != nil || string(sig[:]) != "\x89PNG\r\n\x1a\n" {
		return 0, 0
	}
	// No limit needed: libvips has already gone through these chunks to open the image.
	for {
		var head [8]byte
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return 0, 0
		}
		size := int(binary.BigEndian.Uint32(head[:4]))
		switch string(head[4:]) {
		case "IDAT", "IEND":
			return 0, 0
		case "pHYs":
			var phys [9]byte
			if size != len(phys) {
				return 0, 0
			}
			if _, err := io.ReadFull(r, phys[:]); err != nil || phys[8] != 1 {
				return 0, 0
			}
			return float64(binary.BigEndian.Uint32(phys[:4])) / 1000, float64(binary.BigEndian.Uint32(phys[4:8])) / 1000
		}
		// Skip the data and checksum, without reading what isn't buffered yet.
		skip := size + 4
		if n := r.Buffered(); skip > n {
			if _, err := f.Seek(int64(skip-n), io.SeekCurrent); err != nil {
				return 0, 0
			}
			r.Reset(f)
		} else if _, err := r.Discard(skip); err != nil {
			return 0, 0
		}
	}
}

// webStatementRights returns the normalized xmpRights:WebStatement URI of an
// XMP packet, or "" when it is absent or not a recognised license URI.
func webStatementRights(xmp []byte) string {
	// Cheap filter: most packets never mention it.
	if !bytes.Contains(xmp, []byte("WebStatement")) {
		return ""
	}
	dec := xml.NewDecoder(bytes.NewReader(xmp))
	// Depths of the current element, rdf:RDF, the node that holds the statement's
	// value (the property or its rdf:Description) and the element with its text.
	var depth, rdf, node, leaf int
	var text []byte
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth++; depth > maxXMPDepth {
				return ""
			}
			if rdf == 0 && t.Name == rdfName("RDF") {
				rdf = depth
			}
			// Deeper statements are about something else, such as an ingredient in xmpMM:Pantry.
			isDescription := rdf != 0 && depth == rdf+1
			isProperty := rdf != 0 && depth == rdf+2
			inValue := false
			switch {
			case isProperty && isWebStatement(t.Name):
				node, leaf, text, inValue = depth, depth, nil, true
			case node != 0 && depth == node+1 && t.Name == rdfName("Description"):
				node, inValue = depth, true
			case node != 0 && depth == node+1 && t.Name == rdfName("value"):
				leaf, text, inValue = depth, nil, true
			}
			for _, a := range t.Attr {
				if (isDescription && isWebStatement(a.Name)) ||
					(inValue && (a.Name == rdfName("resource") || a.Name == rdfName("value"))) {
					if r, ok := types.NormalizeRights(a.Value); ok {
						return r
					}
				}
			}
		case xml.CharData:
			if leaf != 0 && depth == leaf {
				text = append(text, t...)
			}
		case xml.EndElement:
			if depth == leaf {
				if r, ok := types.NormalizeRights(string(text)); ok {
					return r
				}
				leaf = 0
			}
			if depth == node {
				node = 0
			}
			if depth == rdf {
				rdf = 0
			}
			depth--
		}
	}
}

func isWebStatement(n xml.Name) bool {
	return n.Space == xmpRightsNS && n.Local == "WebStatement"
}

func rdfName(local string) xml.Name {
	return xml.Name{Space: rdfNS, Local: local}
}
