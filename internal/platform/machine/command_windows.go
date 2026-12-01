//go:build windows

package machine

import (
	"os/exec"
	"syscall"
)

func configureMachineCommand(cmd *exec.Cmd) {
	// The GUI executable must not flash a console when reading the machine ID.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
