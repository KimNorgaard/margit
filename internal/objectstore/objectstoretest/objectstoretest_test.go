package objectstoretest_test

import (
	"testing"

	"github.com/KimNorgaard/margit/internal/objectstore/fake"
	"github.com/KimNorgaard/margit/internal/objectstore/objectstoretest"
)

// Coverage is counted per package, so the suite needs a run of its own
// against the reference implementation.
func TestRun(t *testing.T) {
	objectstoretest.Run(t, func(*testing.T) objectstoretest.Store { return fake.New(nil) })
}
