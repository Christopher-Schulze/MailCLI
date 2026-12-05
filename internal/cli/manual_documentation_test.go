package cli

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
)

const manualTopics = "Overview|For agents|Install and update|Setup|Commands|Workflows|Output contract|Errors and recovery|Limits|" +
	"Reading and search|Drafts and composition|Sending|Visible handoff|Mailbox mutations and batch|Accounts and bindings|" +
	"Mail.app integration|Security|Platform and compatibility|Release and distribution|Architecture|Development"

func validateManualStructure(content string, commands []string) error {
	var headings []string
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "## ") {
			headings = append(headings, strings.TrimPrefix(line, "## "))
		}
	}
	if strings.Join(headings, "|") != manualTopics {
		return fmt.Errorf("manual topics differ: %v", headings)
	}
	for _, command := range commands {
		marker := "- `" + command + "`:"
		if strings.Count(content, marker) != 1 {
			return fmt.Errorf("command %s must have exactly one guide", command)
		}
		_, block, _ := strings.Cut(content, marker)
		block, _, _ = strings.Cut(block, "\n- `")
		block, _, _ = strings.Cut(block, "\n## ")
		if strings.Count(block, "Example:") != 1 ||
			!strings.Contains(block, "Example: `mailcli "+strings.ReplaceAll(command, ".", " ")) ||
			!strings.Contains(block, "main flag") || !strings.Contains(block, "Output:") {
			return fmt.Errorf("command %s lacks flags, its example or output contract", command)
		}
	}
	return nil
}

func TestManualDocumentationStructure(t *testing.T) {
	content := readRepositoryFile(t, "docs/documentation.md")
	var commands []string
	for _, command := range mustCapabilities(t).Commands {
		commands = append(commands, command.ID)
	}
	if err := validateManualStructure(content, commands); err != nil {
		t.Fatal(err)
	}
	for _, workflow := range []struct {
		command string
		anchor  string
	}{
		{"accounts.setup", "linux-account-setup"},
		{"accounts.authorize", "linux-oauth-authorization"},
		{"accounts.remove", "linux-account-setup"},
		{"doctor", "linux-foreground-synchronization-and-diagnostics"},
		{"sync", "linux-synchronization"},
	} {
		guide, _, err := manualCommandExample(content, workflow.command)
		if err != nil || !strings.Contains(guide, "](#"+workflow.anchor+")") {
			t.Errorf("%s must link its Linux workflow at #%s: %v", workflow.command, workflow.anchor, err)
		}
	}
	for _, topic := range strings.Split(manualTopics, "|") {
		if !strings.Contains(content, "["+topic+"](#"+headingAnchor(topic)+")") {
			t.Errorf("manual TOC omits %s", topic)
		}
	}
	anchors := make(map[string]bool)
	for _, line := range strings.Split(content, "\n") {
		if heading, found := strings.CutPrefix(strings.TrimLeft(line, "#"), " "); found && strings.HasPrefix(line, "#") {
			anchors[headingAnchor(heading)] = true
		}
	}
	links := map[string]*regexp.Regexp{
		"docs/documentation.md": regexp.MustCompile(`\]\(#([a-z0-9-]+)\)`),
		"README.md":             regexp.MustCompile(`docs/documentation\.md#([a-z0-9-]+)`),
	}
	for path, pattern := range links {
		for _, match := range pattern.FindAllStringSubmatch(readRepositoryFile(t, path), -1) {
			if !anchors[match[1]] {
				t.Errorf("%s links to missing manual anchor #%s", path, match[1])
			}
		}
	}
}

// headingAnchor mirrors GitHub's heading slugs: lowercase, spaces become
// hyphens, and punctuation other than hyphens is dropped.
func headingAnchor(heading string) string {
	var anchor strings.Builder
	for _, character := range strings.ToLower(heading) {
		switch {
		case character == ' ':
			anchor.WriteRune('-')
		case character == '-' || unicode.IsLetter(character) || unicode.IsDigit(character):
			anchor.WriteRune(character)
		}
	}
	return anchor.String()
}

func TestManualStructureRejectsBrokenContracts(t *testing.T) {
	var fixture strings.Builder
	for _, topic := range strings.Split(manualTopics, "|") {
		fmt.Fprintf(&fixture, "\n## %s\n", topic)
		if topic == "Commands" {
			fixture.WriteString("- `version`: inspect identity; main flag `--json`.\n")
			fixture.WriteString("  Example: `mailcli version --json`. Output: `name`, `version`.\n")
		}
	}
	valid := fixture.String()
	for _, test := range []struct {
		name    string
		content string
		valid   bool
	}{
		{name: "valid", content: valid, valid: true},
		{name: "missing topic", content: strings.Replace(valid, "## Setup", "### Setup", 1)},
		{name: "missing command", content: strings.Replace(valid, "- `version`:", "- `other`:", 1)},
		{name: "missing example", content: strings.Replace(valid, "Example:", "Usage:", 1)},
		{name: "wrong example", content: strings.Replace(valid, "mailcli version", "mailcli doctor", 1)},
		{name: "missing outputs", content: strings.Replace(valid, "Output:", "Result:", 1)},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateManualStructure(test.content, []string{"version"}); (err == nil) != test.valid {
				t.Fatalf("validation = %v, want valid=%t", err, test.valid)
			}
		})
	}
}

func TestManualCommandExamplesMatchPublishedSchemas(t *testing.T) {
	content := readRepositoryFile(t, "docs/documentation.md")
	for _, command := range mustCapabilities(t).Commands {
		t.Run(command.ID, func(t *testing.T) {
			block, arguments, err := manualCommandExample(content, command.ID)
			if err != nil {
				t.Fatal(err)
			}
			flags := schemaFlagsByName(decodeTestCommandSchema(t, command.Schema))
			for index := 0; index < len(arguments); index++ {
				flag, exists := flags[arguments[index]]
				if !exists {
					t.Fatalf("example has an unpublished flag or operand: %s", arguments[index])
				}
				if flag.TakesValue {
					index++
					if index == len(arguments) || strings.HasPrefix(arguments[index], "--") {
						t.Fatalf("example omits value for %s", flag.Name)
					}
				}
			}
			if missing := exampleOmissions(decodeTestCommandSchema(t, command.Schema), arguments); len(missing) != 0 {
				t.Errorf("example omits required input %s", strings.Join(missing, ", "))
			}
			for _, field := range commandDataFields[command.ID] {
				if !strings.Contains(block, "`"+field+"`") {
					t.Errorf("guide omits its published data field %s", field)
				}
			}
		})
	}
}

func manualCommandExample(content, command string) (string, []string, error) {
	_, block, found := strings.Cut(content, "- `"+command+"`:")
	if !found {
		return "", nil, fmt.Errorf("command guide is missing")
	}
	block, _, _ = strings.Cut(block, "\n- `")
	block, _, _ = strings.Cut(block, "\n## ")
	_, example, found := strings.Cut(block, "Example: `")
	if !found {
		return "", nil, fmt.Errorf("command example is missing")
	}
	example, _, _ = strings.Cut(example, "`")
	prefix := "mailcli " + strings.ReplaceAll(command, ".", " ")
	if example != prefix && !strings.HasPrefix(example, prefix+" ") {
		return "", nil, fmt.Errorf("example uses a different command: %s", example)
	}
	return block, strings.Fields(strings.TrimPrefix(example, prefix)), nil
}

// exampleOmissions names the schema-required inputs a complete command example
// omits: required flags, the flags of `required` constraints, one reference
// for `reference_source` (its flag or a positional operand), and one flag of
// each `one_of` and `at_least_one` group unless the example supplies the
// command's JSON input, whose document carries those values.
func exampleOmissions(schema testCommandSchema, arguments []string) []string {
	flags := schemaFlagsByName(schema)
	present := make(map[string]bool)
	positional := 0
	depth := 0
	for index := 0; index < len(arguments); index++ {
		// An optional [...] group is neither positional nor present; a value
		// consumed by its flag never reaches this check.
		before := depth
		depth += strings.Count(arguments[index], "[") - strings.Count(arguments[index], "]")
		if before > 0 || depth > 0 || strings.Contains(arguments[index], "[") {
			continue
		}
		name, _, inline := strings.Cut(arguments[index], "=")
		if !strings.HasPrefix(name, "--") {
			positional++
			continue
		}
		present[name] = true
		if flag, known := flags[name]; known && flag.TakesValue && !inline {
			index++
		}
	}
	supplied := func(name string) bool { return present[name] }
	input := schema.JSONInput != nil && present[schema.JSONInput.Flag]
	var missing []string
	for _, flag := range schema.Flags {
		if flag.Required && !present[flag.Name] {
			missing = append(missing, flag.Name)
		}
	}
	for _, constraint := range schema.Constraints {
		switch constraint.Kind {
		case "required":
			for _, name := range constraint.Flags {
				if !present[name] && !slices.Contains(missing, name) {
					missing = append(missing, name)
				}
			}
		case "reference_source":
			if !slices.ContainsFunc(constraint.Flags, supplied) && (len(constraint.Fields) == 0 || positional == 0) {
				missing = append(missing, strings.Join(append(slices.Clone(constraint.Flags), constraint.Fields...), " or "))
			}
		case "one_of", "at_least_one":
			if !input && !slices.ContainsFunc(constraint.Flags, supplied) {
				missing = append(missing, strings.Join(constraint.Flags, " or "))
			}
		}
	}
	return missing
}

// An optional [...] group in an example supplies nothing, whether it spans
// several tokens or closes on its own token; inputs after it still count.
func TestExampleOmissionsIgnoreOptionalGroups(t *testing.T) {
	schemas := make(map[string]testCommandSchema)
	for _, command := range mustCapabilities(t).Commands {
		schemas[command.ID] = decodeTestCommandSchema(t, command.Schema)
	}
	for _, test := range []struct {
		command string
		example string
		want    []string
	}{
		{command: "mailboxes.resolve", example: "[--account REF] --path INBOX", want: []string{"--account"}},
		{command: "messages.get", example: "[--ref REF] --view plain", want: []string{"--ref or REF"}},
		{command: "messages.move", example: "[--allow-draft --json] --mailbox inbox", want: []string{"--ref or REF"}},
		{command: "messages.move", example: "REF [--json] --mailbox inbox", want: nil},
		{command: "messages.get", example: "--ref REF [--view plain]", want: nil},
	} {
		schema, ok := schemas[test.command]
		if !ok {
			t.Fatalf("command %s is not published", test.command)
		}
		if got := exampleOmissions(schema, strings.Fields(test.example)); !slices.Equal(got, test.want) {
			t.Errorf("%s %s: omissions = %q, want %q", test.command, test.example, got, test.want)
		}
	}
}

// Skill references and the manual show commands as backticked spans. A span that starts with
// a published command (with or without the mailcli prefix) and names at least
// one flag is a complete invocation and must supply every required input.
// Spans are paired per line, so a stray backtick cannot shift later pairs.
func TestInlineCommandExamplesSupplyRequiredInputs(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(repositoryRoot(t), "skills", "*", "references", "*.md"))
	if err != nil || len(files) == 0 {
		t.Fatalf("skill references = %v, %v", files, err)
	}
	skills, err := filepath.Glob(filepath.Join(repositoryRoot(t), "skills", "*", "SKILL.md"))
	if err != nil || len(skills) == 0 {
		t.Fatalf("skill entry files = %v, %v", skills, err)
	}
	files = append(files, skills...)
	files = append(files, filepath.Join(repositoryRoot(t), "docs", "documentation.md"), filepath.Join(repositoryRoot(t), "README.md"))
	commands := mustCapabilities(t).Commands
	slices.SortFunc(commands, func(left, right commandCapability) int {
		return strings.Count(right.ID, ".") - strings.Count(left.ID, ".")
	})
	span := regexp.MustCompile("`([^`]+)`")
	checked := 0
	for _, file := range files {
		relative, err := filepath.Rel(repositoryRoot(t), file)
		if err != nil {
			t.Fatal(err)
		}
		var matches [][]string
		for line := range strings.Lines(readRepositoryFile(t, relative)) {
			matches = append(matches, span.FindAllStringSubmatch(line, -1)...)
		}
		for _, match := range matches {
			text := strings.TrimPrefix(match[1], "mailcli ")
			for _, command := range commands {
				prefix := strings.ReplaceAll(command.ID, ".", " ")
				if !strings.HasPrefix(text, prefix+" ") {
					continue
				}
				arguments := strings.Fields(strings.TrimPrefix(text, prefix))
				if !slices.ContainsFunc(arguments, func(argument string) bool { return strings.HasPrefix(argument, "--") }) {
					break
				}
				checked++
				if missing := exampleOmissions(decodeTestCommandSchema(t, command.Schema), arguments); len(missing) != 0 {
					t.Errorf("%s: `%s` omits required input %s", relative, match[1], strings.Join(missing, ", "))
				}
				break
			}
		}
	}
	if checked == 0 {
		t.Fatal("no skill reference command was checked")
	}
}
