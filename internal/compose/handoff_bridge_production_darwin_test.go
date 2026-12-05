//go:build darwin && !mailcli_compose_test

package compose

import (
	"os/exec"
	"testing"
)

// TestBridgeProtocolUnderTestSwitch runs the protocol tests, which need the
// native test switch, in their own tagged build of this package.
func TestBridgeProtocolUnderTestSwitch(t *testing.T) {
	command := exec.CommandContext(t.Context(), "go", "test", "-mod=readonly", "-tags", "mailcli_compose_test", "-count=1", "-run", "^TestBridgeProtocol", ".")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("tagged bridge protocol tests: %v\n%s", err, output)
	}
}

func TestProductionBridgeHasNoTestSwitch(t *testing.T) {
	if bridgeTestSwitchLinked(t) {
		t.Fatal("untagged build links the native compose test switch")
	}
}
