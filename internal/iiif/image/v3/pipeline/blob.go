package pipeline

/*
#cgo pkg-config: vips
#include <stdlib.h>
#include <vips/vips.h>
*/
import "C"

import (
	"unsafe"

	gv "github.com/davidbyttow/govips/v2/vips"
)

// BlobPrefix copies at most limit bytes of a metadata blob, or returns nil when
// the image has none. ImageRef.GetBlob copies all of it, whatever its size.
func BlobPrefix(img *gv.ImageRef, name string, limit int) []byte {
	cname := C.CString(name)
	defer C.free(unsafe.Pointer(cname))
	ptr := (*C.VipsImage)(imagePtr(img))
	if C.vips_image_get_typeof(ptr, cname) != C.vips_blob_get_type() {
		return nil
	}
	var data unsafe.Pointer
	var size C.size_t
	if C.vips_image_get_blob(ptr, cname, &data, &size) != 0 {
		C.vips_error_clear()
		return nil
	}
	return C.GoBytes(data, C.int(min(uint64(size), uint64(limit))))
}
