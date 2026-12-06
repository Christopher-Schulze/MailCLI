package mailstore

import (
	"path/filepath"
	"testing"
)

// The schema check probes every required table and index; it must do so in a
// small constant number of statements however many indexes the store has.
func TestSchemaCheckUsesAConstantNumberOfStatements(t *testing.T) {
	path := filepath.Join(t.TempDir(), "Envelope Index")
	writer := openTestWriter(t, path)
	createTestSchema(t, writer, "")
	for _, statement := range []string{
		"CREATE INDEX extra_messages_subject ON messages(subject)",
		"CREATE INDEX extra_messages_sender ON messages(sender, date_received)",
		"CREATE INDEX extra_addresses_address ON addresses(address)",
	} {
		if _, err := writer.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	if statements := countValidateSchemaStatements(t, path); statements > 6 {
		t.Fatalf("schema check prepared %d statements, want at most 6", statements)
	}
}
