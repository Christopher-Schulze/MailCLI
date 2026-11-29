package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"sync"
)

var contractDigest = sync.OnceValues(computeContractSHA256)

type platformContract struct {
	operatingSystem string
	architecture    string
	mirror          bool
}

func nativePlatformContract() platformContract {
	return platformContract{operatingSystem: runtime.GOOS, architecture: runtime.GOARCH, mirror: linuxMirrorAvailable}
}

func (platform platformContract) isLinux() bool {
	return platform.operatingSystem == "linux"
}

// computeContractSHA256 identifies the complete published contract: every
// command with its parameter and output schema, the shared $defs, the error
// catalog and the limits. It is independent of the requested view and of the release version.
func computeContractSHA256() (string, error) {
	manifest, err := fullContractManifest()
	if err != nil {
		return "", err
	}
	return contractSHA256Of(manifest)
}

// fullContractManifest is the unscoped manifest with every output schema,
// shared $defs and the complete error catalog attached.
func fullContractManifest() (capabilityManifest, error) {
	schemas, err := embeddedCommandSchemaCatalog()
	if err != nil {
		return capabilityManifest{}, err
	}
	return nativePlatformContract().fullContractManifest(schemas, errorCatalog())
}

func (platform platformContract) fullContractManifest(schemas map[string]json.RawMessage, catalog []errorCatalogEntry) (capabilityManifest, error) {
	manifest, err := platform.capabilities(schemas)
	if err != nil {
		return capabilityManifest{}, err
	}
	if err := attachOutputSchemas(manifest.Commands); err != nil {
		return capabilityManifest{}, err
	}
	manifest.ErrorCodes = selectCatalogErrors(manifest.Commands, catalog)
	if err := platform.publishOutputDefinitions(&manifest); err != nil {
		return capabilityManifest{}, err
	}
	return manifest, nil
}

// contractSHA256Of hashes the canonical CLI JSON of a full manifest with its
// version and digest fields cleared.
func contractSHA256Of(manifest capabilityManifest) (string, error) {
	manifest.Version = ""
	manifest.ContractSHA256 = ""
	payload, err := marshalCLIJSON(manifest)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}
