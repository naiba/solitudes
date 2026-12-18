package router

import "bytes"

// Tests use a fixed image signing key: the real one is created in data/
// under the working directory, which in tests is the source tree.
func init() {
	imageKeyOnce.Do(func() { imageKey = bytes.Repeat([]byte{7}, 32) })
}
