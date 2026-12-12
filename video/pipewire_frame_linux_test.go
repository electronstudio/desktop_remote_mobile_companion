//go:build linux && cgo

package video

import (
	"math"
	"testing"
)

func TestPipewireFrameLayout(t *testing.T) {
	const (
		fullHDRow  = uint32(1920 * 4)
		fullHDSize = uint32(1920 * 1080 * 4)

		spaChunkFlagCorrupted = 1
		spaChunkFlagEmpty     = 2
	)

	tests := []struct {
		name        string
		width       uint32
		height      uint32
		maxsize     uint32
		chunkOffset uint32
		chunkSize   uint32
		stride      int32
		flags       int32
		bpp         int
		wantOffset  uint64
		valid       bool
	}{
		{
			name: "packed full HD", width: 1920, height: 1080,
			maxsize: fullHDSize, chunkSize: fullHDSize, stride: int32(fullHDRow), bpp: 4,
			valid: true,
		},
		{
			name: "padded rows", width: 4, height: 3,
			maxsize: 64, chunkSize: 56, stride: 20, bpp: 4,
			valid: true,
		},
		{
			name: "offset is normalized modulo mapping size", width: 4, height: 3,
			maxsize: 128, chunkOffset: 256 + 8, chunkSize: 128, stride: 16, bpp: 4,
			wantOffset: 8, valid: true,
		},
		{
			name: "chunk one row short", width: 1920, height: 1080,
			maxsize: fullHDSize, chunkSize: fullHDSize - fullHDRow, stride: int32(fullHDRow), bpp: 4,
			valid: false,
		},
		{
			name: "mapping one byte short", width: 1920, height: 1080,
			maxsize: fullHDSize - 1, chunkSize: fullHDSize, stride: int32(fullHDRow), bpp: 4,
			valid: false,
		},
		{
			name: "stride shorter than row", width: 4, height: 3,
			maxsize: 64, chunkSize: 64, stride: 15, bpp: 4,
			valid: false,
		},
		{
			name: "corrupted chunk", width: 4, height: 3,
			maxsize: 64, chunkSize: 48, stride: 16, bpp: 4,
			flags: spaChunkFlagCorrupted, valid: false,
		},
		{
			name: "empty chunk", width: 4, height: 3,
			maxsize: 64, chunkSize: 48, stride: 16, bpp: 4,
			flags: spaChunkFlagEmpty, valid: false,
		},
		{
			name: "frame wraps mapping boundary", width: 4, height: 3,
			maxsize: 64, chunkOffset: 32, chunkSize: 64, stride: 16, bpp: 4,
			valid: false,
		},
		{
			name: "zero height", width: 4, height: 0,
			maxsize: 64, chunkSize: 48, stride: 16, bpp: 4,
			valid: false,
		},
		{
			name: "zero mapping size", width: 4, height: 3,
			maxsize: 0, chunkSize: 48, stride: 16, bpp: 4,
			valid: false,
		},
		{
			name: "frame extent overflows valid data", width: 4, height: math.MaxUint32,
			maxsize: math.MaxUint32, chunkSize: math.MaxUint32, stride: 16, bpp: 4,
			valid: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			offset, valid := pwFrameLayout(
				tt.width, tt.height, tt.maxsize, tt.chunkOffset,
				tt.chunkSize, tt.stride, tt.flags, tt.bpp,
			)
			if valid != tt.valid {
				t.Fatalf("pwFrameLayout() valid = %v, want %v", valid, tt.valid)
			}
			if tt.valid && offset != tt.wantOffset {
				t.Fatalf("offset = %d, want %d", offset, tt.wantOffset)
			}
		})
	}
}
