//go:build !unix

package sandbox

import "os/exec"

// setProcessGroup leaves cmd alone, because process groups exist only on unix.
func setProcessGroup(*exec.Cmd) {}
