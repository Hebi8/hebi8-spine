//go:build !darwin

package webchat

import "errors"

func NativeView(allowed map[string]bool) (*View, error) {
	return nil, errors.New("native Gemini capture requires macOS")
}

func NativeAccess() error {
	_, err := NativeView(nil)
	return err
}
