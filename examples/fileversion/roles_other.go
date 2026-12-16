//go:build !linux

package main

// The re-exec roles of the confined staging area on a platform without
// one: the library offers no body, and the host program fails closed.

import (
	"fmt"

	"github.com/dailz1/go-agent/fileversion"
)

// stageRoleBody has no body for any role on this platform.
func stageRoleBody(fileversion.Role) (serve func() error, exit int, ok bool) {
	return nil, 0, false
}

// serveStageMeasure refuses the measure payload: this platform has no
// staging area.
func serveStageMeasure() error {
	return fmt.Errorf("the measure payload has no body on this platform")
}
