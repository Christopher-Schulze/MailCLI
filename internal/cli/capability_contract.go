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
		return "3fb5683799468f3de9c677d8360458f6e1fa8eb00a07968e035cd1f85a94fe0a", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}:
		return "ef2e65f87bdbe7483a78d4b75f680efbf668aa9eaaaf30b1fd7627d54b39a79f", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64"}:
		return "b02a249b11c07449beaac00d177dcf2a537cb9c7358c6f703cd7dac3e7e96b6c", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64", mirror: true}:
		return "908dab3282d31fe47665888e6a82e0ad7a7ae6938cdb50245143c5e3bae987f5", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64"}:
		return "8023f7c59a201808f149d5f083a76286bca3a75877a1f79c3f437ac750365be6", nil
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
