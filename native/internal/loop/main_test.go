// SPDX-License-Identifier: Apache-2.0

package loop

import (
	"os"
	"testing"

	"github.com/Work-Fort/Adjutant/native/internal/spawn"
)

// TestMain lets the test binary run as the spawn.Tool read helper that
// view_image uses (it re-executes /proc/self/exe).
func TestMain(m *testing.M) {
	spawn.RunHelper(os.Args)
	os.Exit(m.Run())
}
