//go:build windows

package isolate

import "errors"

func isHardlinkUnsupported(err error) bool {
	return errors.Is(err, errors.ErrUnsupported)
}
