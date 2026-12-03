package httpregistry_test

import (
	"testing"

	"github.com/jackc/manifest/internal/archtest"
)

// Manifest packages are independent by default; see archtest.CheckImports
// for how an exception is approved.
func TestImports(t *testing.T) {
	archtest.CheckImports(t, map[string]string{})
}
