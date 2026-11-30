package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"runtime"
	"sync"
)

var contractDigest = sync.OnceValues(nativePlatformContract().contractSHA256)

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

// TestPlatformContractGoldens checks these digests against the canonical
// command schemas, output definitions, error catalog, and limits.
func (platform platformContract) contractSHA256() (string, error) {
	switch platform {
	case platformContract{operatingSystem: "darwin", architecture: "arm64"}:
		return "7e14cdcbc702373a80a1da651385385e7382ef55fbfe07f8de6a5ccb004fdf0d", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}:
		return "8d32e6710d71a811bfc953fd66aae4c6aa210b3d6add2054f383189e65490a96", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64"}:
		return "48648a133dc9d1181750b6386264d579293bd86079e84941e914756889e38890", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64", mirror: true}:
		return "98d022ae98bffe55041e0a0335a2b060a2a47730b6b34d5134630b17ee385dbc", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64"}:
		return "78ca770b2967bc6b9cd929e6d4471f40d7301ddcc0b09f6c8aa38ffc2ae7e31d", nil
	default:
		return platform.computeContractSHA256()
	}
}

func (platform platformContract) computeContractSHA256() (string, error) {
	manifest, err := platform.fullContractManifest()
	if err != nil {
		return "", err
	}
	return contractSHA256Of(manifest)
}

// fullContractManifest is the unscoped manifest with every output schema,
// shared $defs and the complete error catalog attached.
func (platform platformContract) fullContractManifest() (capabilityManifest, error) {
	schemas, err := platform.loadCommandSchemas(commandSchemaFiles, publishedCommandSchemaIDs())
	if err != nil {
		return capabilityManifest{}, err
	}
	manifest, err := platform.capabilities(schemas)
	if err != nil {
		return capabilityManifest{}, err
	}
	if err := attachOutputSchemas(manifest.Commands); err != nil {
		return capabilityManifest{}, err
	}
	manifest.ErrorCodes = selectCatalogErrors(manifest.Commands, platform.buildErrorCatalog())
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
