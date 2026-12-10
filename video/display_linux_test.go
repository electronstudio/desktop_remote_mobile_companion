//go:build linux

package video

import (
	"os"
	"path/filepath"
	"testing"
)

// TestEnumerateCrtcs exercises the DRM display enumeration behind
// --video-display on whatever cards this machine has; it skips on machines
// without usable DRM cards (e.g. CI containers, Windows).
func TestEnumerateCrtcs(t *testing.T) {
	matches, err := filepath.Glob("/dev/dri/card*")
	if err != nil || len(matches) == 0 {
		t.Skip("no /dev/dri/card* devices")
	}
	found := false
	for _, card := range matches {
		f, err := os.OpenFile(card, os.O_RDWR, 0)
		if err != nil {
			t.Logf("%s: cannot open: %v", card, err)
			continue
		}
		f.Close()
		crtcs, err := enumerateCrtcs(card)
		if err != nil {
			t.Errorf("%s: enumerateCrtcs: %v", card, err)
			continue
		}
		found = true
		for i, c := range crtcs {
			if c.CrtcID == 0 || c.W <= 0 || c.H <= 0 {
				t.Errorf("%s display %d: implausible CrtcInfo %+v", card, i, c)
			}
			if c.Name == "" {
				t.Errorf("%s display %d: empty connector name", card, i)
			}
			t.Logf("%s display %d = %s", card, i, c)
		}
	}
	if !found {
		t.Skip("no readable DRM cards")
	}
}
