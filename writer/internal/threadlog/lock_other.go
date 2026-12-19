//go:build !linux

package threadlog

import "context"

func lock(context.Context, string, bool) (func() error, error) {
	return nil, ErrUnsupported
}
