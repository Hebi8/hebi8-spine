//go:build !darwin

package stack

import "errors"

// OpenSafariExtensionPreferences opens Safari's Extensions preferences pane on macOS.
func OpenSafariExtensionPreferences(_ string) error {
	return errors.New("Safari extension preferences are only supported on macOS")
}
