//go:build !linux

package cityagent

import "errors"

// BecomeSubreaper is only available on Linux.
func BecomeSubreaper() error { return errors.New("subreaper is only available on Linux") }
