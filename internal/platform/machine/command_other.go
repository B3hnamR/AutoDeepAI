//go:build !windows

package machine

import "os/exec"

func configureMachineCommand(*exec.Cmd) {}
