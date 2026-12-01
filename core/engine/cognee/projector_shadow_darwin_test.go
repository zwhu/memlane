package cognee

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func cloneProjectionShadowFile(input *os.File, dst string) (bool, error) {
	// Clone the already checked source inode into the private shadow directory.
	err := unix.Fclonefileat(int(input.Fd()), unix.AT_FDCWD, dst, unix.CLONE_NOOWNERCOPY)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("clone %s: %w", input.Name(), err)
	}
	return true, os.Chmod(dst, 0o600)
}
