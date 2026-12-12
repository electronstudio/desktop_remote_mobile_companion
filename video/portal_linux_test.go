//go:build linux

package video

import (
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestPortalSelectSourceTypes(t *testing.T) {
	tests := []struct {
		name      string
		available uint32
		want      uint32
	}{
		{
			name:      "monitor only",
			available: portalSourceTypeMonitor,
			want:      portalSourceTypeMonitor,
		},
		{
			name:      "monitor and window excludes window",
			available: portalSourceTypeMonitor | portalSourceTypeWindow,
			want:      portalSourceTypeMonitor,
		},
		{
			name:      "all portal types offers monitor and virtual",
			available: portalSourceTypeMonitor | portalSourceTypeWindow | portalSourceTypeVirtual,
			want:      uint32(5),
		},
		{
			name:      "monitor and virtual",
			available: portalSourceTypeMonitor | portalSourceTypeVirtual,
			want:      portalSourceTypeMonitor | portalSourceTypeVirtual,
		},
		{
			name:      "virtual only",
			available: portalSourceTypeVirtual,
			want:      portalSourceTypeVirtual,
		},
		{
			name:      "window only falls back to monitor",
			available: portalSourceTypeWindow,
			want:      portalSourceTypeMonitor,
		},
		{
			name:      "no useful types falls back to monitor",
			available: 0,
			want:      portalSourceTypeMonitor,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := portalSelectSourceTypes(tt.available); got != tt.want {
				t.Fatalf("portalSelectSourceTypes(%#x) = %#x, want %#x", tt.available, got, tt.want)
			}
		})
	}
}

func TestPortalParseStreamsVirtualWithoutSize(t *testing.T) {
	// Virtual monitors commonly have no size until PipeWire negotiation.
	// pwOpen then supplies its default size instead of rejecting the stream.
	streams := []interface{}{
		[]interface{}{
			uint32(42),
			map[string]dbus.Variant{
				"source_type": dbus.MakeVariant(portalSourceTypeVirtual),
			},
		},
	}

	nodeID, width, height, err := portalParseStreams(streams)
	if err != nil {
		t.Fatalf("portalParseStreams() error = %v", err)
	}
	if nodeID != 42 || width != 0 || height != 0 {
		t.Fatalf("portalParseStreams() = (%d, %d, %d), want (42, 0, 0)", nodeID, width, height)
	}
}
