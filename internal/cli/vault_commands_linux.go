package cli

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"time"

	"mailcli/internal/accounts"
	"mailcli/internal/credentials"
	"mailcli/internal/mail"
	"mailcli/internal/privatefile"
)

const defaultVaultUnlockTTL = 15 * time.Minute

func runLinuxVaultUnlock(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runLinuxVaultScope(ctx, args, stdout, stderr, true)
}

func runLinuxVaultLock(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	return runLinuxVaultScope(ctx, args, stdout, stderr, false)
}

func runLinuxVaultScope(ctx context.Context, args []string, stdout, stderr io.Writer, unlock bool) int {
	command := "vault.lock"
	flagName := "vault lock"
	if unlock {
		command, flagName = "vault.unlock", "vault unlock"
	}
	flags := newFlagSet(flagName, stderr)
	ref := flags.String("account", "", "interactive vault account reference")
	scopeValue := flags.String("scope", string(credentials.VaultUnlockSession), "keyring scope (session or user)")
	ttl := defaultVaultUnlockTTL
	if unlock {
		flags.DurationVar(&ttl, "ttl", defaultVaultUnlockTTL, "kernel expiry duration in whole seconds")
	}
	jsonOutput := flags.Bool("json", false, "emit JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	scope := credentials.VaultUnlockScope(*scopeValue)
	if *ref == "" || (scope != credentials.VaultUnlockSession && scope != credentials.VaultUnlockUser) ||
		ttl < time.Second || ttl%time.Second != 0 || ttl/time.Second > 1<<32-1 {
		return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "provide an account, a valid keyring scope, and a positive whole-second lifetime for unlock"}, stdout, stderr)
	}
	paths, profile, err := loadLinuxSelectedAccount(ctx, *ref, 0)
	if err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if profile.CredentialBackend != accounts.CredentialVault || profile.Vault == nil ||
		profile.Vault.Mode != accounts.VaultInteractive || profile.Vault.IdentityID == "" || unlock && !profile.Enabled {
		return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "select an interactive identity vault. Migrate a legacy passphrase vault through accounts setup --rekey-vault."}, stdout, stderr)
	}
	if err := credentials.InspectVaultUnlockScope(scope); err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	result := linuxVaultResult{AccountRef: *ref, Scope: string(scope), State: "locked"}
	if unlock {
		passphrase, err := readInteractiveVaultPassphrase(ctx, false)
		if err != nil {
			return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
		}
		vault, err := credentials.OpenInteractiveVault(ctx, paths, profile, passphrase)
		clear(passphrase)
		if err != nil {
			return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
		}
		if err := vault.CacheUnlock(ctx, scope, ttl); err != nil {
			return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
		}
		result.State, result.TTLSeconds = "unlocked", uint64(ttl/time.Second)
	} else if err := credentials.LockCachedInteractiveVault(ctx, paths, profile, scope); err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, command, responseData{Vault: &result})
	}
	writeFormat(stdout, "%s\t%s\t%s\n", result.AccountRef, result.State, result.Scope)
	if unlock {
		writeFormat(stdout, "Expires in %d seconds.\n", result.TTLSeconds)
	}
	return 0
}

func runLinuxVaultGenerateServiceKey(ctx context.Context, _ *mail.Service, args []string, stdout, stderr io.Writer) int {
	const command = "vault.generate-service-key"
	flags := newFlagSet("vault generate-service-key", stderr)
	output := flags.String("output", "", "new owner-private file for the service identity")
	jsonOutput := flags.Bool("json", false, "emit public provisioning data as JSON")
	if code := parseFlags(flags, args, stdout, stderr); code >= 0 {
		return code
	}
	if *output == "" {
		return failCommand(command, *jsonOutput, &mail.ValidationError{Message: "specify a new --output path in an owner-private directory", Flag: "--output"}, stdout, stderr)
	}
	path, err := filepath.Abs(*output)
	if err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	public, private, err := credentials.GenerateServiceKey()
	if err != nil {
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	payload := append(make([]byte, 0, len(private)+1), private...)
	payload = append(payload, '\n')
	defer clear(payload)
	err = privatefile.Update(ctx, filepath.Dir(path), filepath.Base(path), 4096, func(existing []byte) ([]byte, error) {
		if existing != nil {
			return nil, &commandError{code: "invalid_argument", message: "the service identity output already exists"}
		}
		return payload, nil
	})
	if err != nil {
		if _, ok := errors.AsType[*privatefile.PublicationError](err); ok {
			return failCommand(command, *jsonOutput, &commandError{code: "account_credential_publication_unknown",
				message: "inspect the protected output path before generating another service identity", cause: err}, stdout, stderr)
		}
		return failCommand(command, *jsonOutput, linuxAccountFailure(err), stdout, stderr)
	}
	if *jsonOutput {
		return writeSuccess(stdout, command, responseData{Vault: &linuxVaultResult{State: "created", IdentityPath: path, Recipient: public}})
	}
	writeFormat(stdout, "%s\t%s\n", public, path)
	return 0
}
