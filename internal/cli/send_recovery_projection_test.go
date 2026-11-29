package cli

import (
	"encoding/json"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"mailcli/internal/mail"
)

func TestSendRecoveryIdentityProjectionAndOutputContract(t *testing.T) {
	identity := &mail.SendRecoveryIdentity{AccountID: "ACCOUNT", Host: "imap.example.com", Port: 993, Username: "sender@example.com"}
	attempt := &mail.SendAttempt{RecoveryIdentity: identity}
	projected := draftSendAttemptProjection(attempt)
	if projected.RecoveryIdentity == nil || *projected.RecoveryIdentity != *identity || projected.RecoveryIdentity == identity {
		t.Fatal("draft projection lost or aliased original recovery target")
	}
	manifest, _ := fixtureOutputContracts(t)
	payload, err := json.Marshal(projected.RecoveryIdentity)
	if err != nil {
		t.Fatal(err)
	}
	node, ok := manifest.OutputDefinitions[outputDefinitionName(reflect.TypeFor[mail.SendRecoveryIdentity]())]
	if !ok {
		t.Fatal("capabilities omit the public send recovery identity contract")
	}
	if err := validateFixtureNode(payload, node, manifest.OutputDefinitions, "recovery_identity"); err != nil {
		t.Fatal(err)
	}
}

func TestPlatformRecoveryAndWatchOutputContract(t *testing.T) {
	manifest, _ := fixtureOutputContracts(t)
	for _, check := range []struct {
		definition string
		field      string
		published  bool
	}{
		{"send_recovery_identity", "store_uuid", runtime.GOOS == "linux"},
		{"send_recovery_identity", "tls_mode", runtime.GOOS == "linux"},
		{"send_recovery_identity", "auth_method", runtime.GOOS == "linux"},
		{"send_recovery_identity", "sent_mailbox", runtime.GOOS == "linux"},
		{"send_recovery_identity", "sent_uidvalidity", runtime.GOOS == "linux"},
		{"send_observation_baseline", "store_uuid", true},
		{"send_receipt", "sent_mailbox", runtime.GOOS != "linux" || linuxMirrorAvailable},
		{"sync_result", "watch", linuxMirrorAvailable},
	} {
		node := manifest.OutputDefinitions[check.definition]
		published := slices.ContainsFunc(node.Fields, func(field outputNode) bool { return field.Name == check.field })
		if published != check.published {
			t.Errorf("%s.%s published = %t, want %t", check.definition, check.field, published, check.published)
		}
	}
	if _, published := manifest.OutputDefinitions["linux_watch_account"]; published != linuxMirrorAvailable {
		t.Errorf("linux_watch_account published = %t, want %t", published, linuxMirrorAvailable)
	}
}
