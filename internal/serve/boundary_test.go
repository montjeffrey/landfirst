package serve

import (
	"encoding/json"
	"os/exec"
	"testing"
)

// TestDoesNotDirectlyImportModelOrGit mirrors internal/tui/boundary_test.go's
// own test for the same P1-1 rule ("an automated import-boundary test"),
// applied to this package: internal/serve reaches the repository only
// through internal/engine and internal/protocol, never internal/model or
// internal/git directly - see this package's own doc comment (frame.go) for
// why ("every method here does decode params, call the Engine, encode the
// result, and nothing else").
func TestDoesNotDirectlyImportModelOrGit(t *testing.T) {
	out, err := exec.Command("go", "list", "-json", "github.com/montjeffrey/landfirst/internal/serve").Output()
	if err != nil {
		t.Fatalf("go list -json internal/serve: %v", err)
	}
	var pkg struct {
		Imports []string
	}
	if err := json.Unmarshal(out, &pkg); err != nil {
		t.Fatalf("decoding go list output: %v\n%s", err, out)
	}
	if len(pkg.Imports) == 0 {
		t.Fatal("go list reported no imports at all - something is wrong with this test, not the package")
	}
	for _, imp := range pkg.Imports {
		switch imp {
		case "github.com/montjeffrey/landfirst/internal/model", "github.com/montjeffrey/landfirst/internal/git":
			t.Fatalf("internal/serve must not directly import %q - go through internal/engine and internal/protocol instead", imp)
		}
	}
}
