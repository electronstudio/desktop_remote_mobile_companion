//go:build linux

package video

// DRM display enumeration for --video-display (kmsgrab source).
//
// kmsgrab captures exactly one DRM plane's framebuffer. With no crtc_id
// option it grabs the first plane that has an FB attached (libavdevice
// kmsgrab.c: find_plane), which on a multi-monitor desktop means "whichever
// display comes first in plane enumeration". Passing crtc_id makes it select
// the active plane bound to that CRTC instead — one enabled CRTC per
// monitor — which is native per-display selection. This file maps a display
// index (0, 1, 2... in reading order) to the CRTC scanning out that monitor.

/*
#cgo pkg-config: libdrm
#include <xf86drm.h>
#include <xf86drmMode.h>
#include <fcntl.h>
#include <stdlib.h>
#include <unistd.h>

// open is variadic, which cgo cannot call directly.
static int open_drm(const char *path) {
	return open(path, O_RDWR | O_CLOEXEC);
}
*/
import "C"

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"unsafe"
)

// CrtcInfo describes one active display (an enabled CRTC scanning out a
// framebuffer) on a DRM card.
type CrtcInfo struct {
	CrtcID     uint32
	Name       string // connector name(s), e.g. "DP-1"; cloned monitors share a CRTC and join with "+"
	X, Y, W, H int    // position within the desktop and mode resolution
}

func (c CrtcInfo) String() string {
	return fmt.Sprintf("%s %dx%d+%d+%d (crtc %d)", c.Name, c.W, c.H, c.X, c.Y, c.CrtcID)
}

// enumerateCrtcs lists the active displays on the given DRM card in reading
// order (top-to-bottom, left-to-right) — the numbering used by
// --video-display. Only mode queries are issued, so no DRM master rights are
// needed beyond what the process already has for kmsgrab.
func enumerateCrtcs(cardPath string) ([]CrtcInfo, error) {
	cPath := C.CString(cardPath)
	defer C.free(unsafe.Pointer(cPath))

	fd, err := C.open_drm(cPath)
	if err != nil || fd < 0 {
		return nil, fmt.Errorf("open %s: %w", cardPath, err)
	}
	defer C.close(fd)

	res := C.drmModeGetResources(C.int(fd))
	if res == nil {
		return nil, fmt.Errorf("drmModeGetResources on %s failed (no KMS display plane resources)", cardPath)
	}
	defer C.drmModeFreeResources(res)

	var out []CrtcInfo
	byCrtc := map[uint32]int{}
	for _, cid := range unsafe.Slice(res.connectors, res.count_connectors) {
		conn := C.drmModeGetConnector(C.int(fd), cid)
		if conn == nil {
			continue
		}
		// libdrm's handle types are typedef'd pointers (drmModeConnectorPtr
		// etc.), which cgo will not auto-dereference for field access.
		c := (*C.drmModeConnector)(unsafe.Pointer(conn))
		name := connectorName(uint32(c.connector_type), uint32(c.connector_type_id))
		if uint32(c.connection) == uint32(C.DRM_MODE_CONNECTED) && c.encoder_id != 0 {
			if enc := C.drmModeGetEncoder(C.int(fd), c.encoder_id); enc != nil {
				e := (*C.drmModeEncoder)(unsafe.Pointer(enc))
				if crtc := C.drmModeGetCrtc(C.int(fd), e.crtc_id); crtc != nil {
					k := (*C.drmModeCrtc)(unsafe.Pointer(crtc))
					// buffer_id != 0 means the CRTC is actively scanning out.
					if k.buffer_id != 0 {
						info := CrtcInfo{
							CrtcID: uint32(e.crtc_id),
							Name:   name,
							X:      int(k.x),
							Y:      int(k.y),
							W:      int(k.mode.hdisplay),
							H:      int(k.mode.vdisplay),
						}
						if i, ok := byCrtc[info.CrtcID]; ok {
							// Cloned monitors share one CRTC.
							out[i].Name += "+" + name
						} else {
							byCrtc[info.CrtcID] = len(out)
							out = append(out, info)
						}
					}
					C.drmModeFreeCrtc(crtc)
				}
				C.drmModeFreeEncoder(enc)
			}
		}
		C.drmModeFreeConnector(conn)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Y != out[j].Y {
			return out[i].Y < out[j].Y
		}
		return out[i].X < out[j].X
	})
	return out, nil
}

// connectorName formats a DRM connector type/id pair the way the kernel and
// modetest do (e.g. DisplayPort id 0 → "DP-1"), since libdrm does not expose
// a name string on drmModeConnector.
func connectorName(connectorType, connectorTypeID uint32) string {
	var base string
	switch connectorType {
	case uint32(C.DRM_MODE_CONNECTOR_VGA):
		base = "VGA"
	case uint32(C.DRM_MODE_CONNECTOR_DVII):
		base = "DVI-I"
	case uint32(C.DRM_MODE_CONNECTOR_DVID):
		base = "DVI-D"
	case uint32(C.DRM_MODE_CONNECTOR_DVIA):
		base = "DVI-A"
	case uint32(C.DRM_MODE_CONNECTOR_Composite):
		base = "Composite"
	case uint32(C.DRM_MODE_CONNECTOR_SVIDEO):
		base = "SVIDEO"
	case uint32(C.DRM_MODE_CONNECTOR_LVDS):
		base = "LVDS"
	case uint32(C.DRM_MODE_CONNECTOR_Component):
		base = "Component"
	case uint32(C.DRM_MODE_CONNECTOR_9PinDIN):
		base = "DIN"
	case uint32(C.DRM_MODE_CONNECTOR_DisplayPort):
		base = "DP"
	case uint32(C.DRM_MODE_CONNECTOR_HDMIA):
		base = "HDMI-A"
	case uint32(C.DRM_MODE_CONNECTOR_HDMIB):
		base = "HDMI-B"
	case uint32(C.DRM_MODE_CONNECTOR_TV):
		base = "TV"
	case uint32(C.DRM_MODE_CONNECTOR_eDP):
		base = "eDP"
	case uint32(C.DRM_MODE_CONNECTOR_VIRTUAL):
		base = "VIRTUAL"
	case uint32(C.DRM_MODE_CONNECTOR_DSI):
		base = "DSI"
	case uint32(C.DRM_MODE_CONNECTOR_DPI):
		base = "DPI"
	default:
		base = "Unknown"
	}
	return fmt.Sprintf("%s-%d", base, connectorTypeID+1)
}

// DisplayInfo is the caller-facing view of one enumerated display (see
// Displays); Index matches the --video-display numbering.
type DisplayInfo struct {
	Index      int
	Name       string
	X, Y, W, H int
}

// Displays enumerates the active displays on the given DRM card in the
// reading order used by --video-display. Used by the GUI to populate its
// display picker.
func Displays(cardPath string) ([]DisplayInfo, error) {
	crtcs, err := enumerateCrtcs(cardPath)
	if err != nil {
		return nil, err
	}
	out := make([]DisplayInfo, len(crtcs))
	for i, c := range crtcs {
		out[i] = DisplayInfo{Index: i, Name: c.Name, X: c.X, Y: c.Y, W: c.W, H: c.H}
	}
	return out, nil
}

// resolveDisplay maps a --video-display index to the DRM CRTC scanning out
// that monitor, logging the mapping. It returns the crtc_id to pass to
// kmsgrab's crtc_id option.
func resolveDisplay(cardPath string, display int) (int64, error) {
	crtcs, err := enumerateCrtcs(cardPath)
	if err != nil {
		return 0, fmt.Errorf("video: enumerate displays on %s: %w", cardPath, err)
	}
	if display >= len(crtcs) {
		parts := make([]string, len(crtcs))
		for i, c := range crtcs {
			parts[i] = fmt.Sprintf("%d=%s", i, c)
		}
		return 0, fmt.Errorf("video: display %d not found on %s; available displays: %s",
			display, cardPath, strings.Join(parts, ", "))
	}
	c := crtcs[display]
	log.Printf("video: display %d = %s", display, c)
	return int64(c.CrtcID), nil
}
