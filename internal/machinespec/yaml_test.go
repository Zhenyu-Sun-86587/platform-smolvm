package machinespec

import (
	"strings"
	"testing"
)

func TestYAMLMergePatchPreservesNullAndRejectsAmbiguity(t *testing.T) {
	current, err := Decode([]byte(`{"version":1,"labels":{"team":"ops","drop":"old"},"networks":["private"]}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := DecodeYAML(strings.NewReader("labels:\n  team: build\n  drop: ~\nnetworks: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	next, err := Merge(current, raw)
	if err != nil {
		t.Fatal(err)
	}
	if next.Labels["team"] != "build" || len(next.Labels) != 1 || len(next.Networks) != 0 {
		t.Fatalf("unexpected Spec after patch: %+v", next)
	}

	for _, test := range []struct{ name, source string }{
		{"duplicate", "labels: {team: one, 'team': two}"},
		{"non-string key", "labels: {true: yes}"},
		{"alias", "labels: &a {team: foo}\nenv: *a"},
		{"explicit tag", "base: !!str 12"},
		{"merging alias", "labels: {<<: {team: one}}"},
		{"infinite", "version: .inf"},
		{"timestamp", "base: 2026-11-28"},
		{"several documents", "version: 1\n---\nversion: 1"},
		{"top level list", "- labels: {}"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := DecodeYAML(strings.NewReader(test.source)); err == nil {
				t.Fatal("malformed YAML was accepted")
			}
		})
	}
	for _, source := range []string{"version: 1\nsize: {cpu_count: 2.0}", "version: 1\nnetwork: unexpected"} {
		raw, err := DecodeYAML(strings.NewReader(source))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Decode(raw); err == nil {
			t.Fatal("invalid Spec was accepted")
		}
	}
}

func TestYAMLExportOmitsEnvironmentValues(t *testing.T) {
	spec, err := Decode([]byte(`{"version":1,"base":"no","env":{"TOKEN_LITERAL":"fixture-token-value"},
		"secrets":{"TOKEN":"CI_TOKEN"},"labels":{"team":"true"},"packages":["printf foo\n"]}`))
	if err != nil {
		t.Fatal(err)
	}
	yaml, err := ExportYAML(spec)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(yaml), "TOKEN_LITERAL") || strings.Contains(string(yaml), "fixture-token-value") {
		t.Fatal("YAML contains inline environment")
	}
	if spec.Env["TOKEN_LITERAL"] != "fixture-token-value" {
		t.Fatal("export changed the source Spec")
	}
	raw, err := DecodeYAML(strings.NewReader(string(yaml)))
	if err != nil {
		t.Fatal(err)
	}
	redacted, err := Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	if redacted.Env != nil || redacted.Secrets["TOKEN"] != "CI_TOKEN" || redacted.Labels["team"] != "true" ||
		redacted.Base != "no" || len(redacted.Packages) != 1 || redacted.Packages[0] != spec.Packages[0] {
		t.Fatalf("unexpected YAML round trip: %s", yaml)
	}
}
