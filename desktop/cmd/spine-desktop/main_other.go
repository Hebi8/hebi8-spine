//go:build !darwin

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "spine-desktop requires macOS (darwin)")
	os.Exit(1)
}
