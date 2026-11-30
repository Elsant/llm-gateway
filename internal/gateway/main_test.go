package gateway

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package if any test leaves a goroutine running, e.g. a
// stream producer still blocked on a send nobody will receive.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
