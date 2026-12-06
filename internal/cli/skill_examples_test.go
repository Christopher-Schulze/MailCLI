package cli

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// skillCodeSpan matches inline code in skill Markdown.
var skillCodeSpan = regexp.MustCompile("`([^`]+)`")

type skillExampleSchema struct {
	flags       []string
	positionals int
}

// skillExampleSchemas reads every canonical command schema with the flags of
// both platforms, so one example check covers the macOS and Linux skills.
func skillExampleSchemas(t *testing.T) map[string]skillExampleSchema {
	t.Helper()
	paths, err := fs.Glob(commandSchemaFiles, "schemas/*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no command schemas: %v", err)
	}
	schemas := make(map[string]skillExampleSchema, len(paths))
	for _, path := range paths {
		data, err := fs.ReadFile(commandSchemaFiles, path)
		if err != nil {
			t.Fatal(err)
		}
		var document struct {
			ID          string                  `json:"id"`
			Flags       []struct{ Name string } `json:"flags"`
			LinuxFlags  []struct{ Name string } `json:"linux_flags"`
			Positionals []string                `json:"positional_arguments"`
		}
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		id, _, _ := strings.Cut(document.ID, "@")
		schema := skillExampleSchema{positionals: len(document.Positionals)}
		for _, flag := range append(document.Flags, document.LinuxFlags...) {
			schema.flags = append(schema.flags, flag.Name)
		}
		schemas[id] = schema
	}
	return schemas
}

// checkSkillExample validates one runnable call: inline code that starts with
// "mailcli " names a command, uses only its flags and selects an output mode.
func checkSkillExample(example string, schemas map[string]skillExampleSchema) error {
	words := strings.Fields(strings.NewReplacer("[", " ", "]", " ").Replace(example))[1:]
	id, used := "", 0
	for length := min(len(words), 3); length > 0; length-- {
		candidate := strings.Join(words[:length], ".")
		if _, exists := schemas[candidate]; exists {
			id, used = candidate, length
			break
		}
	}
	if id == "" {
		return fmt.Errorf("names no command")
	}
	schema := schemas[id]
	output := false
	positionals := 0
	for index, word := range words[used:] {
		if !strings.HasPrefix(word, "--") {
			previous := ""
			if index > 0 {
				previous = words[used+index-1]
			}
			if !strings.HasPrefix(previous, "--") {
				positionals++
			}
			continue
		}
		name, _, _ := strings.Cut(word, "=")
		// --human is a global output flag that no command schema lists.
		if name != "--human" && !slices.Contains(schema.flags, name) {
			return fmt.Errorf("uses %s, which %s does not publish", name, id)
		}
		output = output || name == "--json" || name == "--human"
	}
	if positionals > schema.positionals {
		return fmt.Errorf("passes %d positional arguments to %s", positionals, id)
	}
	if !output {
		return fmt.Errorf("selects no output mode (--json or --human)")
	}
	return nil
}

func TestSkillExamplesAreRunnableCalls(t *testing.T) {
	schemas := skillExampleSchemas(t)
	checked := 0
	for _, skill := range []string{"mailcli", "mailcli-linux"} {
		for path, document := range skillDocuments(t, skill) {
			for _, match := range skillCodeSpan.FindAllStringSubmatch(document, -1) {
				if !strings.HasPrefix(match[1], "mailcli ") {
					continue
				}
				checked++
				if err := checkSkillExample(match[1], schemas); err != nil {
					t.Errorf("%s: `%s` %v", path, match[1], err)
				}
			}
		}
	}
	if checked < 20 {
		t.Fatalf("checked only %d skill examples", checked)
	}
}

func TestSkillExampleCheckRejectsBrokenCalls(t *testing.T) {
	schemas := skillExampleSchemas(t)
	for _, test := range []struct {
		example string
		want    string
	}{
		{example: "mailcli messages get REF --view plain --json"},
		{example: "mailcli send setup --from ALIAS [--account REF] --json"},
		{example: "mailcli sync --account ACCOUNT --json"},
		{example: "mailcli messages get REF --view plain", want: "selects no output mode"},
		{example: "mailcli messages get REF --colour --json", want: "does not publish"},
		{example: "mailcli messages fetch REF --json", want: "names no command"},
		{example: "mailcli messages list EXTRA --json", want: "positional arguments"},
	} {
		err := checkSkillExample(test.example, schemas)
		if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: err=%v, want %q", test.example, err, test.want)
		}
	}
}
