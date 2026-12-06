package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"testing"
)

func TestPlatformContractGoldens(t *testing.T) {
	for _, fixture := range []struct {
		name     string
		platform platformContract
	}{
		{name: "darwin_arm64", platform: platformContract{operatingSystem: "darwin", architecture: "arm64"}},
		{name: "linux_arm64_mirror", platform: platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}},
		{name: "linux_arm64_diagnostic", platform: platformContract{operatingSystem: "linux", architecture: "arm64"}},
		{name: "linux_amd64_mirror", platform: platformContract{operatingSystem: "linux", architecture: "amd64", mirror: true}},
		{name: "linux_amd64_diagnostic", platform: platformContract{operatingSystem: "linux", architecture: "amd64"}},
		{name: "unlisted_tuple", platform: platformContract{operatingSystem: "linux", architecture: "riscv64"}},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			canonical, err := fixture.platform.computeContractSHA256()
			if err != nil {
				t.Fatal(err)
			}
			digest, err := fixture.platform.contractSHA256()
			if err != nil || digest != canonical {
				t.Fatalf("published contract digest = %q, want %q (%v)", digest, canonical, err)
			}
		})
	}
}

func TestContractSHA256IdentifiesTheFullContract(t *testing.T) {
	platform := nativePlatformContract()
	expected, err := platform.computeContractSHA256()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(expected) {
		t.Fatalf("contract_sha256 = %q", expected)
	}
	again, err := platform.computeContractSHA256()
	if err != nil || again != expected {
		t.Fatalf("contract_sha256 is not deterministic: %q vs %q (%v)", again, expected, err)
	}
	views := [][]string{
		{"--json"}, {"--outputs", "--json"}, {"--limits", "--json"},
		{"--for", "version", "--schemas", "--outputs", "--json"},
	}
	if !platform.isLinux() || platform.mirror {
		views = append(views, []string{"--for", "messages.search", "--json"}, []string{"--for", "sync", "--schemas", "--outputs", "--json"})
	}
	for _, flags := range views {
		code, output, response := captureCapabilitiesJSON(t, flags...)
		if code != 0 || response.Data.Capabilities == nil || response.Data.Capabilities.ContractSHA256 != expected {
			t.Fatalf("capabilities %v: code=%d digest mismatch: %s", flags, code, output)
		}
	}
	var versionOutput bytes.Buffer
	if code := Run(context.Background(), nil, []string{"version", "--json"}, &versionOutput, io.Discard); code != 0 {
		t.Fatalf("version --json exit %d: %s", code, versionOutput.String())
	}
	var version envelope
	if err := json.Unmarshal(versionOutput.Bytes(), &version); err != nil || version.Data.ContractSHA256 != expected {
		t.Fatalf("version --json does not report the contract digest %q: %s (%v)", expected, versionOutput.String(), err)
	}

	// The digest covers the published --outputs contract plus the catalog
	// of --errors all, independent of the version.
	_, output, _ := captureCapabilitiesJSON(t, "--outputs", "--json")
	var published struct {
		Data struct {
			Capabilities capabilityManifest `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(output, &published); err != nil {
		t.Fatal(err)
	}
	_, _, catalog := captureCapabilitiesJSON(t, "--errors", "all", "--json")
	published.Data.Capabilities.ErrorCodes = catalog.Data.Capabilities.ErrorCodes
	publicDefinitionName := regexp.MustCompile(`^[a-z][a-z0-9_.-]*$`)
	for name := range published.Data.Capabilities.OutputDefinitions {
		if !publicDefinitionName.MatchString(name) || strings.Contains(name, "mailcli") {
			t.Errorf("$defs key %q is not a public snake_case type name", name)
		}
	}
	full, err := platform.fullContractManifest()
	if err != nil {
		t.Fatal(err)
	}
	published.Data.Capabilities.Version = full.Version
	published.Data.Capabilities.ContractSHA256 = ""
	limits, err := marshalCLIJSON(full.Limits)
	if err != nil {
		t.Fatal(err)
	}
	if wire := publishedCapabilityLimits(t, output); !bytes.Equal(wire, limits) {
		t.Fatalf("published limits differ from canonical limits: got=%s want=%s", wire, limits)
	}
	// The typed decoder does not retain which nested limits were selected.
	published.Data.Capabilities.Limits.selectedRefs = full.Limits.selectedRefs
	if digest, err := contractSHA256Of(published.Data.Capabilities); err != nil || digest != expected {
		t.Fatalf("published --outputs contract does not reproduce the digest: %q, %v", digest, err)
	}
	full.Version = "9.9.9"
	if digest, err := contractSHA256Of(full); err != nil || digest != expected {
		t.Fatalf("version changed the contract digest: %q, %v", digest, err)
	}
	full.Limits.MaximumDraftBodyBytes++
	if digest, err := contractSHA256Of(full); err != nil || digest == expected {
		t.Fatalf("a changed limit kept the contract digest: %q, %v", digest, err)
	}
	full.Limits.MaximumDraftBodyBytes--
	full.Commands[0].Confirmation += "-changed"
	if digest, err := contractSHA256Of(full); err != nil || digest == expected {
		t.Fatalf("a changed command contract kept the digest: %q, %v", digest, err)
	}
}
