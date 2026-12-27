//go:build !unix

package spine

import "os/exec"

func configureProcessGroup(_ *exec.Cmd) {}
