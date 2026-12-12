package video

import (
	"errors"
	"testing"

	"github.com/asticode/go-astiav"
)

// TestLibx264RequestKeyFrame exercises the actual encoder without a capture
// device or display. Tiny synthetic YUV frames are enough to prove that a PLI/
// FIR-driven request produces an IDR packet and that the request is one-shot.
func TestLibx264RequestKeyFrame(t *testing.T) {
	e, err := newEncoder(Config{
		Source:    "x11grab",
		Encoder:   "libx264",
		FrameRate: 30,
		QP:        24,
	}, sourceX11grab)
	if err != nil {
		t.Skipf("libx264 unavailable: %v", err)
	}
	defer e.free()

	// initEncoder only needs the filtered frame's format properties; encoded
	// input frames are allocated separately by encodeSyntheticFrame below.
	e.filteredFrame.SetWidth(64)
	e.filteredFrame.SetHeight(64)
	e.filteredFrame.SetPixelFormat(astiav.PixelFormatYuv420P)
	if err := e.initEncoder(); err != nil {
		t.Fatalf("init libx264: %v", err)
	}

	if flags := encodeSyntheticFrame(t, e, 1); !flags.Has(astiav.PacketFlagKey) {
		t.Fatal("first encoded packet is not a keyframe")
	}
	if flags := encodeSyntheticFrame(t, e, 2); flags.Has(astiav.PacketFlagKey) {
		t.Fatal("second packet unexpectedly became a keyframe without a request")
	}

	// Duplicate requests before one frame coalesce into one pending IDR.
	e.requestKeyFrame()
	e.requestKeyFrame()
	if flags := encodeSyntheticFrame(t, e, 3); !flags.Has(astiav.PacketFlagKey) {
		t.Fatal("packet after RequestKeyFrame is not a keyframe")
	}
	if flags := encodeSyntheticFrame(t, e, 4); flags.Has(astiav.PacketFlagKey) {
		t.Fatal("keyframe request was not consumed after one encoded frame")
	}
}

func encodeSyntheticFrame(t *testing.T, e *encoder, pts int64) astiav.PacketFlags {
	t.Helper()

	f := astiav.AllocFrame()
	if f == nil {
		t.Fatal("alloc synthetic frame")
	}
	defer f.Free()
	f.SetWidth(64)
	f.SetHeight(64)
	f.SetPixelFormat(astiav.PixelFormatYuv420P)
	if err := f.AllocBuffer(32); err != nil {
		t.Fatalf("alloc synthetic frame buffer: %v", err)
	}
	f.SetPts(pts)
	e.prepareFrame(f)

	if err := e.encodeCodecContext.SendFrame(f); err != nil {
		t.Fatalf("send synthetic frame to libx264: %v", err)
	}

	var flags astiav.PacketFlags
	packets := 0
	for {
		e.encodePacket.Unref()
		err := e.encodeCodecContext.ReceivePacket(e.encodePacket)
		if errors.Is(err, astiav.ErrEagain) || errors.Is(err, astiav.ErrEof) {
			break
		}
		if err != nil {
			t.Fatalf("receive libx264 packet: %v", err)
		}
		flags = e.encodePacket.Flags()
		packets++
	}
	if packets != 1 {
		t.Fatalf("got %d packets for pts %d, want 1 (zerolatency)", packets, pts)
	}
	return flags
}
