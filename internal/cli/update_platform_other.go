//go:build !linux

package cli

import (
	"context"
	"debug/macho"
	"fmt"
	"os/exec"
	"strings"
)

func configurePlatformUpdateEnvironment(environment *updateEnvironment) {
	environment.verifyPackage = verifyReleaseBinary
	environment.installPackage = runReleaseInstaller
}

func verifyReleaseBinary(ctx context.Context, binaryPath string, expectedVersion string) error {
	file, err := macho.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("open Mach-O binary: %w", err)
	}
	cpu := file.Cpu
	closeErr := file.Close()
	if closeErr != nil {
		return closeErr
	}
	if cpu != macho.CpuArm64 {
		return fmt.Errorf("release binary architecture is %s, want arm64", cpu)
	}
	if output, err := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", binaryPath).CombinedOutput(); err != nil {
		return fmt.Errorf("verify code signature: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return verifyBinaryVersion(ctx, binaryPath, expectedVersion)
}
