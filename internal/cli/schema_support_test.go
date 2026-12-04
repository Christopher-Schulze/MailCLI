package cli

import "encoding/json"

func checkedSchemaForCommand(id string) (json.RawMessage, error) {
	schemas, err := embeddedCommandSchemaCatalog()
	if err != nil {
		return nil, err
	}
	return schemaFromCatalog(schemas, id)
}

// schemaForCommand is a best-effort parser hint; capability publication uses
// checkedSchemaForCommand so invalid embedded data cannot become a fallback schema.
func schemaForCommand(id string) json.RawMessage {
	schema, err := checkedSchemaForCommand(id)
	if err != nil {
		return nil
	}
	return schema
}

// Only projection enums are derived in memory; canonical schema metadata stays
// intact and the stored schema source remains unchanged.
func augmentProjectionSchema(id string, source json.RawMessage) (json.RawMessage, error) {
	normalized, err := normalizeSchemaJSON(source)
	if err != nil {
		return nil, err
	}
	return augmentNormalizedProjectionSchema(id, normalized)
}
