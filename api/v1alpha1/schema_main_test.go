package v1alpha1_test

import (
	"os"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
)

func TestMain(m *testing.M) { os.Exit(crdtest.Run(m)) }
