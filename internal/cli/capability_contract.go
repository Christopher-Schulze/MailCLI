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
		return "9da15e3dab69b0c645a3b155e9489ce0ede6783058b567ca8572cf7c4fa3c6d9", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}:
		return "48748f32cb0e861bdc23f9e7f5a97ae620f141e4f9c85a3f702c6a7271c8e6dc", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64"}:
		return "ff29fe759e0a4581b524d4819dbfaba3ac1c9dd001565ff797150db2b529c6a3", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64", mirror: true}:
		return "197902c87f537b6a488146c0437b6f4e293f4cab15057a4b7364dfe6091baea2", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64"}:
		return "0a61e3bc217363b254b4c63b78013dd91316838d6d7396d024ca9b80e72fbe57", nil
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
