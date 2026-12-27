package formula

import (
	"os"
	"strings"
	"testing"
)

func TestReleaseFormulaUsesAtomicGTInstallation(t *testing.T) {
	data, err := os.ReadFile("formulas/gastown-release.formula.toml")
	if err != nil {
		t.Fatalf("read release formula: %v", err)
	}

	text := string(data)
	if !strings.Contains(text, "make build && make safe-install") {
		t.Fatal("release formula must use the supported atomic installation path")
	}

	for _, forbidden := range []string{
		"go build -o $(go env GOPATH)/bin/gt",
		"cp /tmp/gt-test",
		"codesign -f -s -",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("release formula contains unsafe installation command %q", forbidden)
		}
	}
}
