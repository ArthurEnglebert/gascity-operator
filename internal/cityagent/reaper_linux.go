//go:build linux

package cityagent

import (
	"fmt"
	"syscall"
)

const prSetChildSubreaper = 36 // PR_SET_CHILD_SUBREAPER

// BecomeSubreaper makes the calling process adopt orphaned descendants even
// when it is not PID 1. In a container the agent is PID 1 and needs no help;
// this exists so the same behaviour can be tested.
func BecomeSubreaper() error {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0); errno != 0 {
		return fmt.Errorf("prctl(PR_SET_CHILD_SUBREAPER): %w", errno)
	}
	return nil
}
