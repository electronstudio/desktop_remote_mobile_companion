//go:build !linux

package video

import "errors"

// DisplayInfo mirrors the Linux-only type of the same name; on non-Linux
// platforms displays are never enumerated.
type DisplayInfo struct {
	Index      int
	Name       string
	X, Y, W, H int
}

// Displays is a stub on non-Linux platforms: display enumeration backs the
// kmsgrab backend's --video-display and is libdrm-specific.
func Displays(string) ([]DisplayInfo, error) {
	return nil, errors.New("video: display enumeration is only supported on Linux")
}
