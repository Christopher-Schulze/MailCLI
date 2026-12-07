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
		return "dbdfc70fb70427e4b0173a83b2380d457912d0ffa27331a31000bb13b3508b69", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64", mirror: true}:
		return "cd319e67a271180bdb864efa33f17519f10e8c76873d36c3b4abcd39a10fa401", nil
	case platformContract{operatingSystem: "linux", architecture: "arm64"}:
		return "2477204c55e5b80f46237c0f4ec3081b8752200ce42802474337993f380c6738", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64", mirror: true}:
		return "f384b9f46302307d76c32f3c323038de7c6c7427e4caa5177f3b38b06d8ea3fd", nil
	case platformContract{operatingSystem: "linux", architecture: "amd64"}:
		return "5872ae9156c2d1e27e9e81cb2f9817e4a5ea3f063fdfdf3b4e62b2e95c6c689a", nil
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
