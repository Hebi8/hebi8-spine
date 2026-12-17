//go:build !linux && !darwin

package host

func process(int) (string, int, string) { return "", 0, "" }
