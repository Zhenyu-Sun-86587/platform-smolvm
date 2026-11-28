package machinespec

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestMergeMachineSpec(t *testing.T) {
	before, err := Decode([]byte(`{"version":1,"base":"debian","labels":{"remove":"here","retain":"old"},"env":{"OLD":"value"},"networks":["B","a","A"],"packages":["a","b","a"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, patch, expected string
	}{
		{"map keys and replaced lists", `{"labels":{"remove":null,"retain":"new"},"networks":["new"],"packages":["b","c","b"]}`,
			`{"version":1,"base":"debian","labels":{"retain":"new"},"env":{"OLD":"value"},"networks":["new"],"packages":["b","c"]}`},
		{"null clears managed fields", `{"labels":null,"env":null,"networks":null,"packages":null}`,
			`{"version":1,"base":"debian"}`},
		{"omitted fields retain canonical data", `{}`,
			`{"version":1,"base":"debian","labels":{"remove":"here","retain":"old"},"env":{"OLD":"value"},"networks":["a","b"],"packages":["a","b"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			next, err := Merge(before, []byte(test.patch))
			want, expectedErr := Decode([]byte(test.expected))
			if err != nil || expectedErr != nil || next.Hash() != want.Hash() {
				t.Fatalf("merge result %v, errors %v %v", next, err, expectedErr)
			}
		})
	}
	if !reflect.DeepEqual(before.Labels, map[string]string{"remove": "here", "retain": "old"}) {
		t.Fatal("Merge mutated its input")
	}
	for _, invalid := range []string{`{"version":null}`, `{"disk":2}`, `{"labels":{"A":"wrong"}}`, `{"labels":{"a":"x","a":"y"}}`,
		`{"secrets":{"TOKEN":42}}`, `{"networks":["-bad"]}`, `{"delete_after":{"seconds":5,"cron":"* * * * *"}}`} {
		if err := ValidatePatch([]byte(invalid)); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestMachineSpecExpiry(t *testing.T) {
	now := time.Date(2026, 11, 28, 13, 43, 0, 0, time.FixedZone("UTC+8", 8*3600))
	var spec Spec
	for _, step := range []struct {
		patch string
		want  time.Time
	}{
		{`{"version":1,"delete_after":{"seconds":60}}`, now.Add(time.Minute)},
		{`{"delete_after":{"cron":"0 6 * * *"}}`, time.Date(2026, 11, 28, 6, 0, 0, 0, time.UTC)},
		{`{"delete_after":{"seconds":0}}`, time.Time{}},
	} {
		var err error
		if spec.Version == 0 {
			spec, err = Decode([]byte(step.patch))
		} else {
			spec, err = Merge(spec, []byte(step.patch))
		}
		if err != nil {
			t.Fatal(err)
		}
		if step.want.IsZero() {
			if spec.DeleteAfter != nil {
				t.Fatal("deadline was not cleared")
			}
			continue
		}
		if got, err := spec.DeleteAfter.Deadline(now); err != nil || !got.Equal(step.want) {
			t.Fatalf("deadline %v, expected %v, error %v", got, step.want, err)
		}
	}
	raw, _ := json.Marshal(spec)
	if string(raw) != `{"version":1}` {
		t.Fatal(string(raw))
	}
}
