package constant

import "testing"

// Every known tool has a display name and a unit limit.
func TestToolTablesAgree(t *testing.T) {
	if len(ToolNames) != len(ToolMaxUnits) {
		t.Fatalf("%d names, %d unit limits", len(ToolNames), len(ToolMaxUnits))
	}
	for tool := range ToolMaxUnits {
		if ToolNames[tool] == "" {
			t.Errorf("%s has no display name", tool)
		}
	}
}
