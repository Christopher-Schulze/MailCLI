//go:build darwin || linux

package cli

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
)

// outputModeMatrixCommand is one command shape of the output-mode matrix:
// its command words, one value-taking flag with a value, and that flag's name
// for the row that places mode flags where the flag expects its value.
type outputModeMatrixCommand struct {
	words     []string
	options   []string
	valueFlag string
}

type outputModePosition string

const (
	positionBeforeCommand  outputModePosition = "before-command"
	positionBetweenWords   outputModePosition = "between-command-words"
	positionAfterArguments outputModePosition = "after-arguments"
	positionAfterDelimiter outputModePosition = "after-delimiter"
	positionAsFlagValue    outputModePosition = "as-flag-value"
)

// TestResolveOutputModePositionMatrix fixes the output-mode decision for the
// cross product of mode flags, their positions, terminal and pipe stdout and
// one- and two-word commands. Rows are generated; the expectation is the
// normalization rule stated once in expectedOutputMode, never per row.
func TestResolveOutputModePositionMatrix(t *testing.T) {
	commands := []outputModeMatrixCommand{
		{words: []string{"capabilities"}, options: []string{"--for", "messages.search"}, valueFlag: "--for"},
		{words: []string{"batch"}, options: []string{"--input", "requests.jsonl"}, valueFlag: "--input"},
		{words: []string{"messages", "get"}, options: []string{"--ref", "msg_x"}, valueFlag: "--ref"},
		{words: []string{"messages", "search"}, options: []string{"--query", "invoice"}, valueFlag: "--query"},
	}
	modes := map[string][]string{
		"none":  nil,
		"json":  {"--json"},
		"human": {"--human"},
		"both":  {"--json", "--human"},
	}
	positions := []outputModePosition{
		positionBeforeCommand, positionBetweenWords, positionAfterArguments, positionAfterDelimiter, positionAsFlagValue,
	}
	terminal := openTestTerminal(t)
	rows := 0
	for _, command := range commands {
		for _, modeName := range []string{"none", "json", "human", "both"} {
			tokens := modes[modeName]
			for _, position := range positions {
				if position == positionBetweenWords && len(command.words) < 2 {
					continue
				}
				for _, stdoutIsTerminal := range []bool{false, true} {
					rows++
					args := outputModeMatrixArgs(command, tokens, position)
					name := strings.Join([]string{strings.Join(command.words, "."), modeName, string(position), terminalLabel(stdoutIsTerminal)}, "/")
					t.Run(name, func(t *testing.T) {
						var stdout io.Writer = &bytes.Buffer{}
						if stdoutIsTerminal {
							stdout = terminal
						}
						wantArgs, wantJSON, wantErr := expectedOutputMode(command, tokens, position, stdoutIsTerminal)
						gotArgs, gotJSON, err := ResolveOutputMode(slices.Clone(args), stdout, "")
						if (err != nil) != wantErr {
							t.Fatalf("args=%q error=%v, want error=%t", args, err, wantErr)
						}
						if wantErr {
							return
						}
						if gotJSON != wantJSON || !slices.Equal(gotArgs, wantArgs) {
							t.Fatalf("args=%q: got json=%t normalized=%q, want json=%t normalized=%q", args, gotJSON, gotArgs, wantJSON, wantArgs)
						}
					})
				}
			}
		}
	}
	// 2 one-word commands x 4 positions + 2 two-word commands x 5 positions,
	// times 4 modes and 2 stdout kinds.
	if rows != 144 {
		t.Fatalf("matrix rows = %d, want 144", rows)
	}
}

func terminalLabel(stdoutIsTerminal bool) string {
	if stdoutIsTerminal {
		return "terminal"
	}
	return "pipe"
}

// outputModeMatrixArgs places the mode tokens at one position of the command.
func outputModeMatrixArgs(command outputModeMatrixCommand, tokens []string, position outputModePosition) []string {
	var args []string
	switch position {
	case positionBeforeCommand:
		args = append(append(args, tokens...), command.words...)
		args = append(args, command.options...)
	case positionBetweenWords:
		args = append(args, command.words[0])
		args = append(append(args, tokens...), command.words[1:]...)
		args = append(args, command.options...)
	case positionAfterArguments:
		args = append(append(append(args, command.words...), command.options...), tokens...)
	case positionAfterDelimiter:
		args = append(append(append(args, command.words...), command.options...), "--")
		args = append(args, tokens...)
	case positionAsFlagValue:
		args = append(append(args, command.words...), command.valueFlag)
		args = append(args, tokens...)
	}
	return args
}

// expectedOutputMode states the rule: a mode flag counts only outside flag
// values and before the -- delimiter; a value-taking flag consumes exactly the
// next argument; conflicting counted flags fail; counted flags are removed and
// the mode is the counted flag, else JSON unless stdout is a terminal; JSON
// output inserts --json directly after the command words.
func expectedOutputMode(command outputModeMatrixCommand, tokens []string, position outputModePosition, stdoutIsTerminal bool) ([]string, bool, bool) {
	counted := tokens
	switch position {
	case positionAfterDelimiter:
		counted = nil
	case positionAsFlagValue:
		if len(tokens) > 0 {
			counted = tokens[1:]
		}
	}
	explicit := ""
	for _, token := range counted {
		mode := strings.TrimPrefix(token, "--")
		if explicit != "" && explicit != mode {
			return nil, false, true
		}
		explicit = mode
	}
	jsonOutput := !stdoutIsTerminal
	if explicit != "" {
		jsonOutput = explicit == "json"
	}
	var remaining []string
	switch position {
	case positionAfterDelimiter:
		remaining = outputModeMatrixArgs(command, tokens, position)
	case positionAsFlagValue:
		remaining = append(append(slices.Clone(command.words), command.valueFlag), tokens[:min(1, len(tokens))]...)
	default:
		remaining = append(slices.Clone(command.words), command.options...)
	}
	if jsonOutput {
		remaining = slices.Insert(remaining, len(command.words), "--json")
	}
	return remaining, jsonOutput, false
}
