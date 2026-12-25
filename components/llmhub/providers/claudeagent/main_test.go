package claudeagent

import (
	"os"
	"testing"

	"go.uber.org/goleak"
)

// TestMain is also the fake claude: the tests start this test binary with fakeMarker as its
// first argument. Otherwise it fails the package if a test leaves a goroutine running, which
// a claude that was not ended does.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == fakeMarker {
		os.Exit(fakeClaude(os.Args[2:]))
	}
	goleak.VerifyTestMain(m)
}
