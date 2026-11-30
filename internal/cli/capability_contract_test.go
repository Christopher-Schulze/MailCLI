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
		platform platformContract
		digest   string
	}{
		{platformContract{operatingSystem: "darwin", architecture: "arm64"}, "ec63c151c7cc0fc8375b581be2a7f00e49aa5cd5c6d48ade7b1cf54d59da187b"},
		{platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}, "0bfcaacab33d3949abbb2b173da92a39e5e3d83eff407b00711274bdd814a37f"},
	} {
		t.Run(fixture.platform.operatingSystem, func(t *testing.T) {
			schemas, err := fixture.platform.loadCommandSchemas(commandSchemaFiles, publishedCommandSchemaIDs())
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := fixture.platform.fullContractManifest(schemas, fixture.platform.buildErrorCatalog())
			if err != nil {
				t.Fatal(err)
			}
			digest, err := contractSHA256Of(manifest)
			if err != nil || digest != fixture.digest {
				t.Fatalf("published contract digest = %q, want %q (%v)", digest, fixture.digest, err)
			}
		})
	}
}

func TestContractSHA256IdentifiesTheFullContract(t *testing.T) {
	expected, err := computeContractSHA256()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(expected) {
		t.Fatalf("contract_sha256 = %q", expected)
	}
	again, err := computeContractSHA256()
	if err != nil || again != expected {
		t.Fatalf("contract_sha256 is not deterministic: %q vs %q (%v)", again, expected, err)
	}
	for _, flags := range [][]string{
		{"--json"}, {"--outputs", "--json"}, {"--limits", "--json"},
		{"--for", "messages.search", "--json"}, {"--for", "sync", "--schemas", "--outputs", "--json"},
	} {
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

	// The digest covers the published --outputs contract, independent of the version.
	_, output, _ := captureCapabilitiesJSON(t, "--outputs", "--json")
	var published struct {
		Data struct {
			Capabilities capabilityManifest `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(output, &published); err != nil {
		t.Fatal(err)
	}
	publicDefinitionName := regexp.MustCompile(`^[a-z][a-z0-9_.-]*$`)
	for name := range published.Data.Capabilities.OutputDefinitions {
		if !publicDefinitionName.MatchString(name) || strings.Contains(name, "mailcli") {
			t.Errorf("$defs key %q is not a public snake_case type name", name)
		}
	}
	full, err := fullContractManifest()
	if err != nil {
		t.Fatal(err)
	}
	published.Data.Capabilities.Version = full.Version
	published.Data.Capabilities.ContractSHA256 = ""
	if full.Limits.selectedRefs != nil {
		// The typed decoder does not retain which limits were present on the wire.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(publishedCapabilityLimits(t, output), &fields); err != nil {
			t.Fatal(err)
		}
		for name := range fields {
			published.Data.Capabilities.Limits.selectedRefs = append(published.Data.Capabilities.Limits.selectedRefs, name)
		}
	}
	if digest, err := contractSHA256Of(published.Data.Capabilities); err != nil || digest != expected {
		t.Fatalf("published --outputs contract does not reproduce the digest: %q, %v", digest, err)
	}
	full.Version = "9.9.9"
	if digest, err := contractSHA256Of(full); err != nil || digest != expected {
		t.Fatalf("version changed the contract digest: %q, %v", digest, err)
	}
	full.Limits.MaximumBatchItems++
	if digest, err := contractSHA256Of(full); err != nil || digest == expected {
		t.Fatalf("a changed limit kept the contract digest: %q, %v", digest, err)
	}
	full.Limits.MaximumBatchItems--
	full.Commands[0].Confirmation += "-changed"
	if digest, err := contractSHA256Of(full); err != nil || digest == expected {
		t.Fatalf("a changed command contract kept the digest: %q, %v", digest, err)
	}
}
