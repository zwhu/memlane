//go:build !darwin

package bridge

import "time"

var elapsedOrigin = time.Now()

func elapsedNow() time.Duration { return time.Since(elapsedOrigin) }
