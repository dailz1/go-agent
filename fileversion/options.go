package fileversion

import (
	"fmt"
)

// Option customizes Create and Open. The limit options are meaningful only
// for Create; Open takes limits from the persisted meta and ignores them.
type Option func(*options)

type options struct {
	quota   int64
	maxBlob int64
	fs      fsys
}

// WithQuota caps the bytes the store may keep under objects/: positive or
// exactly -1, which removes the limit. The default is 10 GiB.
func WithQuota(bytes int64) Option {
	return func(o *options) { o.quota = bytes }
}

// WithMaxBlob caps the size of one admittable object: positive and at most
// the 4 GiB decode cap. The default is 1 GiB.
func WithMaxBlob(bytes int64) Option {
	return func(o *options) { o.maxBlob = bytes }
}

// withFS replaces the filesystem seam. Tests install the power-loss model
// through it.
func withFS(f fsys) Option {
	return func(o *options) { o.fs = f }
}

func newOptions(opts []Option) options {
	o := options{quota: defaultQuotaBytes, maxBlob: defaultMaxBlobBytes, fs: osFS{}}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// validateLimits is the one Limits rule shared by Create, SetLimits and
// meta parsing: the quota is positive or exactly -1, and MaxBlob is
// positive and within the decode cap.
func validateLimits(quota, maxBlob int64) error {
	if quota != -1 && quota <= 0 {
		return fmt.Errorf("fileversion: quota %d: %w", quota, ErrInvalid)
	}
	if maxBlob <= 0 || maxBlob > maxDecodeBytes {
		return fmt.Errorf("fileversion: max blob %d: %w", maxBlob, ErrInvalid)
	}
	return nil
}
