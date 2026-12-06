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
		return "520bb6289544e4d49bcbb13bd0fe72b121a8747e75e6c8c6ba4d56be26ce0bed", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}:
		return "4bc28f76b9ce1717887bafe1e1b8836a4caee97300542258e8a7d72b9d3fcafe", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64"}:
		return "7afad8e38609f9ecd03212b85e13f93cedef6da58f09b7948bd4ac9334b57dcf", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64", mirror: true}:
		return "d01929ca18a3c671bc6e021d563d8057fd803c26422f507538db900208fd9f1c", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64"}:
		return "398d93920a8ebfdb343c3b162d5ac4266c2e1a90b7fbb2e9d61ad7c8581ca7b5", nil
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
