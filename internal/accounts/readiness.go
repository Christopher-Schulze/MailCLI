package accounts

import (
	"path/filepath"
	"strings"
	"time"
)

type VaultMode string

const (
	VaultInteractive VaultMode = "interactive"
	VaultService     VaultMode = "service"
)

type VaultSettings struct {
	Mode           VaultMode `json:"mode"`
	Recipient      string    `json:"recipient,omitempty"`
	CredentialName string    `json:"credential_name,omitempty"`
}

func validateVaultSettings(backend CredentialBackend, settings *VaultSettings) error {
	if settings == nil {
		return nil
	}
	if backend != CredentialVault {
		return invalid("vault settings require the vault credential backend")
	}
	switch settings.Mode {
	case VaultInteractive:
		if settings.Recipient == "" && settings.CredentialName == "" {
			return nil
		}
	case VaultService:
		name := settings.CredentialName
		if strings.HasPrefix(settings.Recipient, "age1") && validText(settings.Recipient, 128, true) &&
			(name == "" || (validText(name, 128, true) && filepath.Base(name) == name && name != "." && name != "..")) {
			return nil
		}
	}
	return invalid("invalid vault mode, public recipient or supervisor credential name")
}

type LegState string

const (
	LegUnconfigured LegState = "unconfigured"
	LegReady        LegState = "ready"
	LegAuthRequired LegState = "auth_required"
	LegPolicyDenied LegState = "policy_rejected"
	LegUnavailable  LegState = "transport_failed"
)

type LegReadiness struct {
	State      LegState  `json:"state"`
	Code       string    `json:"code,omitempty"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
}

type Readiness struct {
	ObservedAt time.Time    `json:"observed_at"`
	IMAP       LegReadiness `json:"imap"`
	SMTP       LegReadiness `json:"smtp"`
}

func validateReadiness(account Account) error {
	if account.Readiness == nil {
		return nil
	}
	if account.Readiness.ObservedAt.IsZero() ||
		!validLegReadiness(account.Readiness.IMAP, account.IMAP != nil) ||
		!validLegReadiness(account.Readiness.SMTP, account.SMTP != nil) {
		return invalid("invalid account readiness observation")
	}
	return nil
}

func validLegReadiness(readiness LegReadiness, configured bool) bool {
	switch readiness.State {
	case LegUnconfigured:
		return !configured && readiness.Code == "" && readiness.ObservedAt.IsZero()
	case LegReady:
		return configured && readiness.Code == ""
	case LegAuthRequired, LegPolicyDenied, LegUnavailable:
		return configured && validText(readiness.Code, 64, true)
	}
	return false
}
