package module_test

import (
	"os/exec"
	"strings"
	"testing"
)

// The gateway stays apart from the manager and from Multica: it must not
// require either's module, directly or indirectly.
func TestTheModuleRequiresNeitherTheManagerNorMultica(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "all").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -m all: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if lines[0] != "sandbox-gateway" {
		t.Fatalf("go list -m all listed an unexpected module set: %q", out)
	}
	for _, l := range lines[1:] {
		mod := strings.Fields(l)[0]
		if mod == "sandbox-manager" || strings.HasPrefix(mod, "sandbox-manager/") || strings.Contains(mod, "multica") {
			t.Errorf("the module requires %s", l)
		}
	}
}
