package main

import (
	"strings"
	"testing"
)

func TestChangedLineAdvisories(t *testing.T) {
	const path = "internal/api/dto/search.go"
	const expansion = path + ":8:2: warning: CL012: local expansion enum"
	const enum = path + ":7:2: warning: CL013: enum conversion (lines 7-9)"
	const log = path + ":1:2: LL010: lost clock"
	const compiler = path + ":1:2: undefined: variable"
	const blocking = path + ":8:2: CL007: type suffix"
	const afterBlock = ":2: missing whitespace below this line (after-block)"
	const existingBrace = path + ":7" + afterBlock
	const changedBrace = path + ":8" + afterBlock
	const removedGap = path + ":5" + afterBlock
	const schema = "ent/schema/journal.go"
	const schemaDefault = schema + ":8:2: warning: CL014: literal default"
	const commandLog = "cmd/server/main.go:8:2: LL001: missing context"
	changed := changes{
		ranges:       map[string][]lineRange{path: {{start: 8, end: 8}}},
		deletedAfter: map[string][]int{path: {5}},
		untracked:    map[string]bool{schema: true, "cmd/server/main.go": true},
	}

	for _, tc := range []struct {
		name     string
		input    string
		output   string
		blocking int
	}{
		{"visible on changed field", expansion, expansion + "\n", 0},
		{"ignored on untouched field", path + ":7:2: warning: CL012: existing enum", "", 0},
		{"span crosses a changed line", enum, enum + "\n", 0},
		{"new statement below an unchanged brace", existingBrace, existingBrace + "\n", 1},
		{"new brace above an unchanged statement", changedBrace, changedBrace + "\n", 1},
		{"deleted blank line after a brace", removedGap, removedGap + "\n", 1},
		{"deletion leaves other checks alone", path + ":5:2: CL007: type suffix", "", 0},
		{"unchanged block and next line", path + ":6" + afterBlock, "", 0},
		{"schema pilot does not extend spacing", schema + ":7" + afterBlock, "", 0},
		{"log checkpoint stays silent", path + ":8:2: warning: LL008: checkpoint", "", 0},
		{"log errors block outside the diff", log, log + "\n", 1},
		{"changed command logs still block", commandLog, commandLog + "\n", 1},
		{"schema pilot does not extend loglint", schema + ":8:2: LL004: print\n" + schemaDefault, schemaDefault + "\n", 0},
		{"compiler errors still block", compiler, compiler + "\n", 1},
		{"other rules still block", expansion + "\n" + blocking, expansion + "\n" + blocking + "\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output strings.Builder
			count, err := changed.filter(".", strings.NewReader(tc.input), &output)
			if err != nil {
				t.Fatal(err)
			}
			if count != tc.blocking || output.String() != tc.output {
				t.Fatalf("got %d blocking and %q, want %d and %q", count, output.String(), tc.blocking, tc.output)
			}
		})
	}
}
