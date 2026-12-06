package mailstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

const (
	supportedStoreVersion     = "4"
	supportedMinorVersion     = "74003"
	supportedFrameworkVersion = "3826.700.81"
	// Reported profile strings come from the store file and are echoed into
	// output, so they must stay short and well formed.
	maximumMinorVersionLength     = 10
	maximumFrameworkVersionLength = 32
)

type schemaCapability struct {
	StoreUUID        string
	StoreVersion     string
	MinorVersion     string
	FrameworkVersion string
	ProfileVerified  bool
	Fingerprint      string
}

func validateSchema(
	ctx context.Context,
	database *sql.DB,
) (result schemaCapability, resultErr error) {
	connection, err := database.Conn(ctx)
	if err != nil {
		return schemaCapability{}, fmt.Errorf("acquire Envelope Index schema connection: %w", err)
	}
	defer joinCloseError(&resultErr, connection, "Envelope Index schema connection")
	var facts []string
	requiredColumns := requiredColumnCapabilities()
	requiredIndexes := requiredIndexCapabilities()
	tables := sortedKeys(requiredColumns)
	for _, table := range tables {
		columns, err := tableColumns(ctx, connection, table)
		if err != nil {
			return schemaCapability{}, err
		}
		for name, expectedType := range requiredColumns[table] {
			actualType, exists := columns[name]
			if !exists || (expectedType != "" && actualType != expectedType) {
				return schemaCapability{}, operationError(
					"unsupported_mail_store_schema",
					fmt.Sprintf("Envelope Index lacks required capability %s.%s", table, name),
				)
			}
			facts = append(facts, table+"."+name+":"+actualType)
		}
	}
	for _, table := range sortedIndexKeys(requiredIndexes) {
		indexes, err := tableIndexes(ctx, connection, table)
		if err != nil {
			return schemaCapability{}, err
		}
		for _, required := range requiredIndexes[table] {
			if !hasIndexPrefix(indexes, required) {
				return schemaCapability{}, operationError(
					"unsupported_mail_store_schema",
					fmt.Sprintf("Envelope Index lacks required %s index on %s", table, strings.Join(required, ",")),
				)
			}
			facts = append(facts, table+"#"+strings.Join(required, ","))
		}
	}
	capability, err := readSchemaProperties(ctx, connection)
	if err != nil {
		return schemaCapability{}, err
	}
	// The profile checks run after the capability checks. Any minor version and
	// writer stamp of store version 4 opens once every required column and index
	// verifies; only the exact verified profile is verified, every other one is
	// unverified: matching columns do not prove unchanged semantics.
	if err := validateStoreProfile(capability); err != nil {
		return schemaCapability{}, err
	}
	capability.ProfileVerified = capability.MinorVersion == supportedMinorVersion &&
		capability.FrameworkVersion == supportedFrameworkVersion
	facts = append(facts,
		"store_version:"+capability.StoreVersion,
		"minor_version:"+capability.MinorVersion,
		"framework_version:"+capability.FrameworkVersion,
	)
	sort.Strings(facts)
	digest := sha256.Sum256([]byte(strings.Join(facts, "\n")))
	capability.Fingerprint = hex.EncodeToString(digest[:])
	return capability, nil
}

// validateStoreProfile refuses a store whose generation or identity MailCLI
// cannot read, naming the failed check.
func validateStoreProfile(capability schemaCapability) error {
	refuse := func(format string, values ...any) error {
		return operationError("unsupported_mail_store_schema", fmt.Sprintf(format, values...))
	}
	switch {
	case capability.StoreVersion != supportedStoreVersion:
		return refuse("Envelope Index store version %q is unsupported; MailCLI reads store version %s",
			boundedProfileText(capability.StoreVersion), supportedStoreVersion)
	case !wellFormedVersion(capability.MinorVersion, maximumMinorVersionLength, false):
		return refuse("Envelope Index minor version %q is malformed", boundedProfileText(capability.MinorVersion))
	case !wellFormedVersion(capability.FrameworkVersion, maximumFrameworkVersionLength, true):
		return refuse("Envelope Index framework version %q is malformed", boundedProfileText(capability.FrameworkVersion))
	case !validUUID(capability.StoreUUID):
		return refuse("Envelope Index store UUID is invalid")
	}
	return nil
}

// wellFormedVersion accepts 1 to limit digits, with single dots between digit
// groups when dotted is set.
func wellFormedVersion(value string, limit int, dotted bool) bool {
	if value == "" || len(value) > limit || value[0] == '.' || value[len(value)-1] == '.' || strings.Contains(value, "..") {
		return false
	}
	for _, character := range []byte(value) {
		digit := character >= '0' && character <= '9'
		if !digit && (!dotted || character != '.') {
			return false
		}
	}
	return true
}

// boundedProfileText keeps a refused store value short in the error message.
func boundedProfileText(value string) string {
	const limit = 40
	if len(value) > limit {
		return value[:limit] + "..."
	}
	return value
}

func requiredColumnCapabilities() map[string]map[string]string {
	return map[string]map[string]string{
		"properties": {
			"ROWID": "INTEGER", "key": "", "value": "",
		},
		"mailboxes": {
			"ROWID": "INTEGER", "url": "TEXT", "total_count": "INTEGER",
			"unread_count": "INTEGER", "deleted_count": "INTEGER", "source": "INTEGER",
		},
		"messages": {
			"ROWID": "INTEGER", "message_id": "INTEGER", "global_message_id": "INTEGER",
			"remote_id": "INTEGER", "remote_mailbox": "INTEGER",
			"sender": "INTEGER", "subject": "INTEGER", "summary": "INTEGER",
			"date_sent": "INTEGER", "date_received": "INTEGER", "mailbox": "INTEGER",
			"flags": "INTEGER", "read": "INTEGER", "flagged": "INTEGER",
			"deleted": "INTEGER", "size": "INTEGER", "conversation_id": "INTEGER",
			"type": "INTEGER", "display_date": "INTEGER", "flag_color": "INTEGER",
		},
		"addresses": {
			"ROWID": "INTEGER", "address": "TEXT", "comment": "TEXT",
		},
		"subjects": {
			"ROWID": "INTEGER", "subject": "TEXT",
		},
		"summaries": {
			"ROWID": "INTEGER", "summary": "TEXT",
		},
		"recipients": {
			"ROWID": "INTEGER", "message": "INTEGER", "address": "INTEGER",
			"type": "INTEGER", "position": "INTEGER",
		},
		"attachments": {
			"ROWID": "INTEGER", "message": "INTEGER", "attachment_id": "TEXT", "name": "TEXT",
		},
		"labels": {
			"message_id": "INTEGER", "mailbox_id": "INTEGER",
		},
		"server_messages": {
			"message": "INTEGER", "mailbox": "INTEGER", "junk_level": "INTEGER",
			"draft": "INTEGER", "replied": "INTEGER", "forwarded": "INTEGER",
		},
	}
}

func requiredIndexCapabilities() map[string][][]string {
	return map[string][][]string{
		"messages":    {{"mailbox", "date_received"}, {"deleted", "date_received"}},
		"labels":      {{"mailbox_id"}},
		"recipients":  {{"message", "position", "type", "address"}},
		"attachments": {{"message", "attachment_id"}},
		// List, search, thread, source and send queries correlate on
		// server_messages.message; without the index every row is a full scan.
		"server_messages": {{"message"}},
	}
}

func tableColumns(
	ctx context.Context,
	connection *sql.Conn,
	table string,
) (result map[string]string, resultErr error) {
	rows, err := connection.QueryContext(ctx, "PRAGMA table_xinfo("+quoteIdentifier(table)+")")
	if err != nil {
		return nil, fmt.Errorf("read Envelope Index %s columns: %w", table, err)
	}
	defer joinCloseError(&resultErr, rows, "Envelope Index column rows")
	columns := make(map[string]string)
	for rows.Next() {
		var identifier int
		var name string
		var columnType string
		var notNull int
		var defaultValue sql.NullString
		var primaryKey int
		var hidden int
		if err := rows.Scan(
			&identifier, &name, &columnType, &notNull, &defaultValue, &primaryKey, &hidden,
		); err != nil {
			return nil, fmt.Errorf("scan Envelope Index %s column: %w", table, err)
		}
		columns[name] = strings.ToUpper(columnType)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Envelope Index %s columns: %w", table, err)
	}
	return columns, nil
}

func tableIndexes(ctx context.Context, connection *sql.Conn, table string) ([][]string, error) {
	rows, err := connection.QueryContext(ctx, "PRAGMA index_list("+quoteIdentifier(table)+")")
	if err != nil {
		return nil, fmt.Errorf("read Envelope Index %s indexes: %w", table, err)
	}
	var names []string
	for rows.Next() {
		var sequence int
		var name string
		var unique int
		var origin string
		var partial int
		if err := rows.Scan(&sequence, &name, &unique, &origin, &partial); err != nil {
			resultErr := fmt.Errorf("scan Envelope Index %s index: %w", table, err)
			joinCloseError(&resultErr, rows, "Envelope Index index rows")
			return nil, resultErr
		}
		if partial == 0 {
			names = append(names, name)
		}
	}
	if err := rows.Err(); err != nil {
		resultErr := fmt.Errorf("iterate Envelope Index %s indexes: %w", table, err)
		joinCloseError(&resultErr, rows, "Envelope Index index rows")
		return nil, resultErr
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close Envelope Index %s index list: %w", table, err)
	}
	var indexes [][]string
	for _, name := range names {
		indexRows, err := connection.QueryContext(ctx, "PRAGMA index_info("+quoteIdentifier(name)+")")
		if err != nil {
			return nil, fmt.Errorf("read Envelope Index index %s: %w", name, err)
		}
		var columns []string
		for indexRows.Next() {
			var sequence int
			var identifier int
			var column sql.NullString
			if err := indexRows.Scan(&sequence, &identifier, &column); err != nil {
				resultErr := fmt.Errorf("scan Envelope Index index %s: %w", name, err)
				joinCloseError(&resultErr, indexRows, "Envelope Index index detail rows")
				return nil, resultErr
			}
			// SQLite reports NULL for expression/rowid keys. Keep their
			// positions so they cannot become named-column capabilities.
			columns = append(columns, column.String)
		}
		if err := indexRows.Err(); err != nil {
			resultErr := fmt.Errorf("iterate Envelope Index index %s: %w", name, err)
			joinCloseError(&resultErr, indexRows, "Envelope Index index detail rows")
			return nil, resultErr
		}
		if err := indexRows.Close(); err != nil {
			return nil, fmt.Errorf("close Envelope Index index %s: %w", name, err)
		}
		indexes = append(indexes, columns)
	}
	return indexes, nil
}

func readSchemaProperties(
	ctx context.Context,
	connection *sql.Conn,
) (result schemaCapability, resultErr error) {
	rows, err := connection.QueryContext(ctx, `
		SELECT key, value FROM properties
		WHERE key IN ('UUID', 'version', 'minor_version', 'last_write_framework_version')
	`)
	if err != nil {
		return schemaCapability{}, fmt.Errorf("read Envelope Index properties: %w", err)
	}
	defer joinCloseError(&resultErr, rows, "Envelope Index property rows")
	values := make(map[string]string, 4)
	seen := make(map[string]struct{}, 4)
	for rows.Next() {
		var key string
		var value string
		if err := rows.Scan(&key, &value); err != nil {
			return schemaCapability{}, operationError(
				"unsupported_mail_store_schema",
				fmt.Sprintf("scan Envelope Index property: %v", err),
			)
		}
		if _, exists := seen[key]; exists {
			return schemaCapability{}, operationError(
				"unsupported_mail_store_schema",
				fmt.Sprintf("Envelope Index contains duplicate schema property key %q", key),
			)
		}
		seen[key] = struct{}{}
		values[key] = value
	}
	if err := rows.Err(); err != nil {
		return schemaCapability{}, fmt.Errorf("iterate Envelope Index properties: %w", err)
	}
	return schemaCapability{
		StoreUUID: values["UUID"], StoreVersion: values["version"],
		MinorVersion:     values["minor_version"],
		FrameworkVersion: values["last_write_framework_version"],
	}, nil
}

func hasIndexPrefix(indexes [][]string, required []string) bool {
	for _, columns := range indexes {
		if len(columns) < len(required) {
			continue
		}
		matches := true
		for index, column := range required {
			if columns[index] != column {
				matches = false
				break
			}
		}
		if matches {
			return true
		}
	}
	return false
}

func quoteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func sortedKeys(values map[string]map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedIndexKeys(values map[string][][]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
