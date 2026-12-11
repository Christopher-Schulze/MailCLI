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
	allColumns, err := schemaColumns(ctx, connection, tables)
	if err != nil {
		return schemaCapability{}, err
	}
	for _, table := range tables {
		columns := allColumns[table]
		for name, expectedType := range requiredColumns[table] {
			actualType, exists := columns[name]
			if !exists || (expectedType != "" && actualType != expectedType) {
				return schemaCapability{}, operationError(
					"mail_store_version_unsupported",
					fmt.Sprintf("Envelope Index lacks required capability %s.%s", table, name),
				)
			}
			facts = append(facts, table+"."+name+":"+actualType)
		}
	}
	indexTables := sortedIndexKeys(requiredIndexes)
	allIndexes, err := schemaIndexes(ctx, connection, indexTables)
	if err != nil {
		return schemaCapability{}, err
	}
	for _, table := range indexTables {
		indexes := allIndexes[table]
		for _, required := range requiredIndexes[table] {
			if !hasIndexPrefix(indexes, required) {
				return schemaCapability{}, operationError(
					"mail_store_version_unsupported",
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
	case !wellFormedVersion(capability.StoreVersion, maximumMinorVersionLength, false):
		return refuse("Envelope Index store version %q is malformed", boundedProfileText(capability.StoreVersion))
	case capability.StoreVersion != supportedStoreVersion:
		return operationError("mail_store_version_unsupported",
			fmt.Sprintf("Envelope Index store version %q is unsupported; MailCLI reads store version %s",
				boundedProfileText(capability.StoreVersion), supportedStoreVersion))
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

// schemaColumns reads the columns of every table in one statement through the
// table-valued pragma_table_xinfo; a missing table contributes no rows.
func schemaColumns(
	ctx context.Context,
	connection *sql.Conn,
	tables []string,
) (result map[string]map[string]string, resultErr error) {
	var query strings.Builder
	for index, table := range tables {
		if index > 0 {
			query.WriteString(" UNION ALL ")
		}
		literal := quoteLiteral(table)
		query.WriteString("SELECT " + literal + ", name, type FROM pragma_table_xinfo(" + literal + ")")
	}
	rows, err := connection.QueryContext(ctx, query.String())
	if err != nil {
		return nil, fmt.Errorf("read Envelope Index columns: %w", err)
	}
	defer joinCloseError(&resultErr, rows, "Envelope Index column rows")
	columns := make(map[string]map[string]string, len(tables))
	for rows.Next() {
		var table, name, columnType string
		if err := rows.Scan(&table, &name, &columnType); err != nil {
			return nil, fmt.Errorf("scan Envelope Index column: %w", err)
		}
		if columns[table] == nil {
			columns[table] = make(map[string]string)
		}
		columns[table][name] = strings.ToUpper(columnType)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Envelope Index columns: %w", err)
	}
	return columns, nil
}

// schemaIndexes reads the key columns of every non-partial index of the tables
// in one statement, joining pragma_index_list with pragma_index_info.
func schemaIndexes(
	ctx context.Context,
	connection *sql.Conn,
	tables []string,
) (result map[string][][]string, resultErr error) {
	var lists strings.Builder
	for index, table := range tables {
		if index > 0 {
			lists.WriteString(" UNION ALL ")
		}
		literal := quoteLiteral(table)
		lists.WriteString("SELECT " + literal + " AS table_name, name FROM pragma_index_list(" + literal + ") WHERE partial = 0")
	}
	rows, err := connection.QueryContext(ctx, "SELECT list.table_name, list.name, info.name FROM ("+
		lists.String()+") AS list, pragma_index_info(list.name) AS info ORDER BY list.table_name, list.name, info.seqno")
	if err != nil {
		return nil, fmt.Errorf("read Envelope Index indexes: %w", err)
	}
	defer joinCloseError(&resultErr, rows, "Envelope Index index rows")
	indexes := make(map[string][][]string, len(tables))
	var currentTable, currentIndex string
	for rows.Next() {
		var table, name string
		var column sql.NullString
		if err := rows.Scan(&table, &name, &column); err != nil {
			return nil, fmt.Errorf("scan Envelope Index index: %w", err)
		}
		if table != currentTable || name != currentIndex {
			indexes[table] = append(indexes[table], nil)
			currentTable, currentIndex = table, name
		}
		// SQLite reports NULL for expression/rowid keys. Keep their
		// positions so they cannot become named-column capabilities.
		last := len(indexes[table]) - 1
		indexes[table][last] = append(indexes[table][last], column.String)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Envelope Index indexes: %w", err)
	}
	return indexes, nil
}

func quoteLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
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
