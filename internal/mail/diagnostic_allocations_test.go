package mail

import (
	"slices"
	"testing"
)

func TestContentDiagnosticKeysDoNotAllocate(t *testing.T) {
	collector := contentDiagnosticCollector{values: []ContentDiagnostic{}}
	collector.add("html_removed_element", "script", "")
	collector.add("html_removed_attribute", "a", "onclick")
	collector.add("html_removed_element", "script", "")
	want := []ContentDiagnostic{
		{Code: "html_removed_element", Element: "script"},
		{Code: "html_removed_attribute", Element: "a", Attribute: "onclick"},
	}
	if !slices.Equal(collector.values, want) {
		t.Fatalf("diagnostics = %+v, want %+v", collector.values, want)
	}
	if allocations := testing.AllocsPerRun(500, func() {
		collector.add("html_removed_attribute", "a", "onclick")
	}); allocations != 0 {
		t.Fatalf("a repeated diagnostic allocates %.0f times, want 0", allocations)
	}
}
