package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"debug/elf"
	"debug/macho"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

func verifyLinuxReleaseManifest(checksums []byte, releaseVersion string) error {
	prefix := "mailcli_" + releaseVersion + "_"
	seen := make(map[string]bool, 3)
	for line := range strings.Lines(string(checksums)) {
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != sha256.Size*2 {
			return updateFailure("update_checksum_invalid", "invalid entry in signed release manifest")
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return updateFailure("update_checksum_invalid", "invalid digest in signed release manifest")
		}
		asset := strings.TrimPrefix(fields[1], "*")
		switch asset {
		case prefix + "linux_amd64.tar.gz", prefix + "linux_arm64.tar.gz", prefix + "darwin_arm64.tar.gz":
		default:
			return updateFailure("update_checksum_invalid", "unexpected artifact in signed release manifest")
		}
		if seen[asset] {
			return updateFailure("update_checksum_invalid", "duplicate artifact in signed release manifest")
		}
		seen[asset] = true
	}
	return nil
}

func verifyStaticLinuxELF(binaryPath, architecture string) (resultErr error) {
	expected := elf.EM_X86_64
	if architecture == "arm64" {
		expected = elf.EM_AARCH64
	}
	file, err := elf.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("open Linux ELF: %w", err)
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	if file.Class != elf.ELFCLASS64 || file.Data != elf.ELFDATA2LSB || file.Machine != expected || file.Type != elf.ET_EXEC || file.Entry == 0 {
		return fmt.Errorf("release binary does not match the expected static Linux %s ELF", architecture)
	}
	for _, segment := range file.Progs {
		if segment.Type == elf.PT_INTERP || segment.Type == elf.PT_DYNAMIC {
			return fmt.Errorf("release ELF requires a dynamic loader or dynamic libraries")
		}
	}
	return nil
}

func verifyReleaseChecksum(archiveName string, archive []byte, checksums []byte) error {
	expected, err := checksumForArchive(archiveName, string(checksums))
	if err != nil {
		return contextualUpdateFailure("update_checksum_invalid", "verify release checksums", err)
	}
	actual := sha256.Sum256(archive)
	if !bytes.Equal(actual[:], expected) {
		return updateFailure("update_checksum_mismatch", "release archive checksum does not match SHA256SUMS")
	}
	return nil
}

func verifyReleaseSignature(checksums []byte, encodedSignature []byte, publicKey ed25519.PublicKey) error {
	if len(publicKey) != ed25519.PublicKeySize {
		return updateFailure("update_signature_invalid", "pinned Ed25519 release key is invalid")
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(encodedSignature)))
	if err != nil || len(signature) != ed25519.SignatureSize {
		return updateFailure("update_signature_invalid", "release signature is not valid base64 Ed25519 data")
	}
	if !ed25519.Verify(publicKey, checksums, signature) {
		return updateFailure("update_signature_invalid", "SHA256SUMS signature does not match the pinned release key")
	}
	return nil
}

func parseReleasePublicKey(encoded string) (ed25519.PublicKey, error) {
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("expected a base64 Ed25519 public key")
	}
	return ed25519.PublicKey(decoded), nil
}

func checksumForArchive(archiveName string, checksums string) ([]byte, error) {
	var matched string
	for _, line := range strings.Split(checksums, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != archiveName {
			continue
		}
		if matched != "" {
			return nil, fmt.Errorf("SHA256SUMS contains duplicate entries for %s", archiveName)
		}
		matched = fields[0]
	}
	if matched == "" {
		return nil, fmt.Errorf("SHA256SUMS does not contain %s", archiveName)
	}
	decoded, err := hex.DecodeString(matched)
	if err != nil || len(decoded) != sha256.Size {
		return nil, fmt.Errorf("SHA256SUMS contains an invalid digest for %s", archiveName)
	}
	return decoded, nil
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

func verifyInstalledBinary(ctx context.Context, binaryPath string, expectedVersion string) error {
	return verifyBinaryVersion(ctx, binaryPath, expectedVersion)
}

// versionProbeCommand runs `version` with plain output: a piped invocation
// prints JSON by default, and the probes compare the `mailcli X.Y.Z` line.
func versionProbeCommand(ctx context.Context, binaryPath string) *exec.Cmd {
	command := exec.CommandContext(ctx, binaryPath, "version")
	for _, entry := range command.Environ() {
		if !strings.HasPrefix(entry, "MAILCLI_OUTPUT=") {
			command.Env = append(command.Env, entry)
		}
	}
	command.Env = append(command.Env, "MAILCLI_OUTPUT=human")
	return command
}

func verifyBinaryVersion(ctx context.Context, binaryPath string, expectedVersion string) error {
	output, err := versionProbeCommand(ctx, binaryPath).CombinedOutput()
	if err != nil {
		return fmt.Errorf("run installed binary: %w: %s", err, strings.TrimSpace(string(output)))
	}
	want := "mailcli " + expectedVersion
	if strings.TrimSpace(string(output)) != want {
		return fmt.Errorf("version output is %q, want %q", strings.TrimSpace(string(output)), want)
	}
	return nil
}
