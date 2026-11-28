//go:build !linux

package cli

func configurePlatformUpdateEnvironment(environment *updateEnvironment) {
	environment.verifyPackage = verifyReleaseBinary
	environment.installPackage = runReleaseInstaller
}
