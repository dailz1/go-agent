//go:build !linux

package fileversion

import "context"

const lockOpenFlags = 0

func (*Store) lockExclusive(context.Context) (func(), error) { return nil, ErrUnsupported }
func (*Store) lockSharedNB() (func(), error)                 { return nil, ErrUnsupported }
func (*Store) lockExclusiveNB() (func(), error)              { return nil, ErrUnsupported }
func (*Store) gateShared() (func(), error)                   { return nil, ErrUnsupported }
func (*Store) gateExclusiveNB() (func(), error)              { return nil, ErrUnsupported }
func (*Store) registerHolder(context.Context) error          { return ErrUnsupported }
func (*Store) holderExited(string) bool                      { return false }
