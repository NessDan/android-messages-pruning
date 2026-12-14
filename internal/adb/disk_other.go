//go:build !darwin && !linux && !windows

package adb

import "errors"

func freeDiskBytes(string) (uint64, error) {
	return 0, errors.ErrUnsupported
}
