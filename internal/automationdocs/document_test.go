package automationdocs

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestDescriptionSourceBoundsAndCredentials(t *testing.T) {
	fakeKey := "fake-provider-value-93817012"
	source := "const cloudApiKey: string = '" + fakeKey + "';\n" +
		"const token = \"ghp_1234567fake-key-890\";\n" +
		"const endpoint = \"https://service:unusual-credential@tenant.test\";\n" +
		"every(\"15m\", () => console.log(\"heartbeat\"));\n" + strings.Repeat("日", MaxInput)
	value := Prepare("/workspace/heartbeat.run.ts", []File{{Path: "heartbeat.run.ts", Content: source}}, false)
	if !value.Truncated || len(value.Files) != 1 || !utf8.ValidString(value.Files[0].Content) ||
		len(value.Files[0].Content)+len(value.Files[0].Path) > MaxInput {
		t.Fatalf("unexpected bounded source metadata: truncated=%t files=%d", value.Truncated, len(value.Files))
	}
	content := value.Files[0].Content
	for _, removed := range []string{fakeKey, "ghp_1234567fake-key-890", "unusual-credential"} {
		if strings.Contains(content, removed) {
			t.Fatalf("credential fixture was not removed: %q", removed)
		}
	}
	if !strings.Contains(content, "[REDACTED]") || !strings.Contains(content, `every("15m"`) {
		t.Fatal("source should preserve the real schedule and include the redaction marker")
	}
}

func TestDescriptionReusesNameAndGraphOrder(t *testing.T) {
	first := &Guide{Name: "Heartbeat", Nodes: []Node{{ID: "tick"}, {ID: "count"}}}
	raw, err := json.Marshal(Document{
		Name: "Renamed by model", Summary: "Uses Bearer abcdefijklmnop1 to count",
		Nodes: []Node{{ID: "count", Label: "Count"}, {ID: "report", Label: "Report"}, {ID: "tick", Label: "Tick"}},
		Edges: []Edge{{From: "tick", To: "count"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	value, err := Parse(raw, first)
	if err != nil {
		t.Fatal(err)
	}
	if value.Name != first.Name || value.Nodes[0].ID != "tick" || value.Nodes[1].ID != "count" || value.Nodes[2].ID != "report" ||
		strings.Contains(value.Summary, "abcdefijklmnop1") {
		t.Fatalf("unexpected stable description: %+v", value)
	}
}
