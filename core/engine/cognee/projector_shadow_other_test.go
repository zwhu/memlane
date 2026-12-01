//go:build !darwin

package cognee

import "os"

func cloneProjectionShadowFile(*os.File, string) (bool, error) {
	return false, nil
}
