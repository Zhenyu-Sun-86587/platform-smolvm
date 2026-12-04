// Package machinespec defines the versioned public machine configuration.
package machinespec

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"sandbox-platform/internal/networklabels"
)

const Version = 1

var (
	ErrInvalid = errors.New("invalid machine spec")
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	appToolkit = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	appAccount = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	labelName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_./-]{0,62}$`)
)

type Spec struct {
	Version            int               `json:"version" yaml:"version"`
	Base               string            `json:"base,omitempty" yaml:"base,omitempty"`
	Size               *Size             `json:"size,omitempty" yaml:"size,omitempty"`
	Env                map[string]string `json:"env,omitempty" yaml:"env,omitempty"`
	Secrets            map[string]string `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	Labels             map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`
	Connections        map[string]string `json:"connections,omitempty" yaml:"connections,omitempty"`
	Agents             []string          `json:"agents,omitempty" yaml:"agents,omitempty"`
	Networks           []string          `json:"networks,omitempty" yaml:"networks,omitempty"`
	Isolated           *bool             `json:"isolated,omitempty" yaml:"isolated,omitempty"`
	Packages           []string          `json:"packages,omitempty" yaml:"packages,omitempty"`
	DeleteAfter        *DeleteAfter      `json:"delete_after,omitempty" yaml:"delete_after,omitempty"`
	AutoSuspend        *bool             `json:"auto_suspend,omitempty" yaml:"auto_suspend,omitempty"`
	AutoHibernate      *bool             `json:"auto_hibernate,omitempty" yaml:"auto_hibernate,omitempty"`
	IdleIgnoreOutbound *bool             `json:"idle_ignore_outbound,omitempty" yaml:"idle_ignore_outbound,omitempty"`
	LiveComputeGrowth  *bool             `json:"live_compute_growth,omitempty" yaml:"live_compute_growth,omitempty"`
	MemoryForkProfile  string            `json:"memory_fork_profile,omitempty" yaml:"memory_fork_profile,omitempty"`
}

type Size struct {
	CPUs    uint8  `json:"cpu_count,omitempty" yaml:"cpu_count,omitempty"`
	Memory  uint32 `json:"memory_mib,omitempty" yaml:"memory_mib,omitempty"`
	Storage uint64 `json:"storage_gib,omitempty" yaml:"storage_gib,omitempty"`
	Overlay uint64 `json:"overlay_gib,omitempty" yaml:"overlay_gib,omitempty"`
}

func invalid(field, reason string) error {
	return fmt.Errorf("%w: %s %s", ErrInvalid, field, reason)
}

// ResolveIsolation reconciles the two forms of the same creation setting.
func ResolveIsolation(explicit, inSpec *bool) (*bool, error) {
	if explicit == nil {
		return inSpec, nil
	}
	if inSpec != nil && *explicit != *inSpec {
		return nil, invalid("isolated", "conflicts with spec.isolated")
	}
	return explicit, nil
}

func Decode(raw []byte) (Spec, error) {
	return decode(raw, true)
}

func decode(raw []byte, complete bool) (Spec, error) {
	object, err := fields(raw)
	if err != nil {
		return Spec{}, err
	}
	var spec Spec
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&spec); err != nil {
		return Spec{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if (complete || object["version"] != nil) && spec.Version != Version {
		return Spec{}, invalid("version", "must be 1")
	}
	if spec.Base != "" && (len(spec.Base) > 255 || strings.ContainsAny(spec.Base, "\x00\r\n")) {
		return Spec{}, invalid("base", "is invalid")
	}
	if spec.Size != nil {
		var size map[string]json.RawMessage
		if err := json.Unmarshal(object["size"], &size); err != nil {
			return Spec{}, invalid("size", "must be an object")
		}
		for key, raw := range size {
			if bytes.Equal(raw, []byte("0")) {
				return Spec{}, invalid("size."+key, "must be positive")
			}
		}
		if *spec.Size == (Size{}) {
			spec.Size = nil
		}
	}
	if err := validateMaps(object, spec, complete); err != nil {
		return Spec{}, err
	}
	if len(spec.Connections) > 64 {
		return Spec{}, invalid("connections", "allows at most 64 app bindings")
	}
	for toolkit, connection := range spec.Connections {
		if !complete && connection == "" {
			continue
		}
		if !appToolkit.MatchString(toolkit) || !appAccount.MatchString(connection) {
			return Spec{}, invalid("connections."+toolkit, "must select an authorized connection ID or alias")
		}
	}
	for _, provider := range spec.Agents {
		if !appAccount.MatchString(provider) {
			return Spec{}, invalid("agents", "contains an unsupported account provider")
		}
	}
	slices.Sort(spec.Agents)
	spec.Agents = slices.Compact(spec.Agents)
	if complete && spec.Isolated != nil && *spec.Isolated && (len(spec.Connections) > 0 || len(spec.Agents) > 0) {
		return Spec{}, invalid("isolated", "does not accept personal app connections or agent accounts")
	}
	spec.Networks, err = networklabels.Canonical(spec.Networks)
	if err != nil {
		return Spec{}, invalid("networks", err.Error())
	}
	seen := make(map[string]bool, len(spec.Packages))
	unique := make([]string, 0, len(spec.Packages))
	if len(spec.Packages) > 64 {
		return Spec{}, invalid("packages", "requires at most 64 commands")
	}
	for _, command := range spec.Packages {
		if strings.TrimSpace(command) == "" || len(command) > 8192 || strings.ContainsRune(command, 0) {
			return Spec{}, invalid("packages", "contains an invalid command")
		}
		if !seen[command] {
			unique = append(unique, command)
			seen[command] = true
		}
	}
	spec.Packages = unique
	if spec.DeleteAfter != nil {
		if err := spec.DeleteAfter.validate(); err != nil {
			return Spec{}, err
		}
		if spec.DeleteAfter.Seconds != nil && *spec.DeleteAfter.Seconds == 0 {
			spec.DeleteAfter = nil
		}
	}
	return spec, nil
}

func validateMaps(object map[string]json.RawMessage, spec Spec, complete bool) error {
	if len(spec.Env)+len(spec.Secrets) > 256 {
		return invalid("environment", "allows at most 256 entries")
	}
	for _, name := range []string{"env", "secrets", "labels"} {
		var value map[string]json.RawMessage
		if raw := object[name]; raw != nil {
			if err := json.Unmarshal(raw, &value); err != nil {
				return invalid(name, "must be an object")
			}
		}
		for key, raw := range value {
			valid := envName.MatchString(key)
			if name == "labels" {
				valid = validLabelKey(key)
			}
			if !valid || complete && bytes.Equal(raw, []byte("null")) {
				return invalid(name+"."+key, "is invalid")
			}
			if !complete && bytes.Equal(raw, []byte("null")) {
				delete(spec.Secrets, key)
			}
		}
	}
	for key, value := range spec.Env {
		if len(value) > 32<<10 || strings.ContainsRune(value, 0) {
			return invalid("env."+key, "has an invalid value")
		}
	}
	for key, value := range spec.Secrets {
		if !envName.MatchString(value) {
			return invalid("secrets."+key, "must name a catalog secret")
		}
		if _, exists := spec.Env[key]; complete && exists {
			return invalid("secrets."+key, "conflicts with an environment value")
		}
	}
	return ValidateLabels(spec.Labels)
}

func fields(raw []byte) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, invalid("document", "must be a JSON object")
	}
	if !utf8.Valid(raw) {
		return nil, invalid("document", "must be UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if err := checkKeys(d); err != nil {
		return nil, err
	}
	return object, nil
}

// Reject duplicate keys recursively so YAML, JSON and builders have one meaning.
func checkKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return invalid(name, "is duplicated")
			}
			seen[name] = true
			if err := checkKeys(d); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := checkKeys(d); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}

func ValidatePatch(patch []byte) error {
	_, err := decode(patch, false)
	return err
}

func Merge(current Spec, patch []byte) (Spec, error) {
	if err := ValidatePatch(patch); err != nil {
		return Spec{}, err
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return Spec{}, err
	}
	object, err := mergeObjects(raw, patch)
	if err != nil {
		return Spec{}, err
	}
	return Decode(object)
}

func mergeObjects(original, patch json.RawMessage) (json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if len(original) != 0 && original[0] == '{' {
		if err := json.Unmarshal(original, &out); err != nil {
			return nil, err
		}
	}
	var changes map[string]json.RawMessage
	if err := json.Unmarshal(patch, &changes); err != nil {
		return nil, err
	}
	for key, value := range changes {
		switch {
		case bytes.Equal(value, []byte("null")):
			delete(out, key)
		case value[0] == '{' && key != "delete_after":
			next, err := mergeObjects(out[key], value)
			if err != nil {
				return nil, err
			}
			out[key] = next
		default:
			out[key] = value
		}
	}
	return json.Marshal(out)
}

func (s Spec) Hash() string {
	raw, _ := json.Marshal(s)
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
}

func validLabelKey(key string) bool {
	return labelName.MatchString(key) && !strings.HasPrefix(key, "platform.") &&
		!strings.HasPrefix(key, "platform/") && !strings.HasPrefix(key, "deepfork/") &&
		!strings.HasPrefix(key, "boxd/")
}

func ValidateLabels(labels map[string]string) error {
	if len(labels) > 64 {
		return invalid("labels", "allows at most 64 entries")
	}
	for key, value := range labels {
		if !validLabelKey(key) || !utf8.ValidString(value) || utf8.RuneCountInString(value) > 256 || strings.ContainsRune(value, 0) {
			return invalid("labels."+key, "has an invalid key or value")
		}
	}
	return nil
}

type LabelChange struct {
	Set        map[string]string  `json:"set,omitempty"`
	Remove     []string           `json:"remove,omitempty"`
	ReplaceAll *map[string]string `json:"replace_all,omitempty"`
}

func (c LabelChange) Apply(current map[string]string) (map[string]string, error) {
	if c.ReplaceAll != nil {
		if c.Set != nil || c.Remove != nil || *c.ReplaceAll == nil {
			return nil, invalid("replace_all", "must be a map and cannot accompany set or remove")
		}
		return maps.Clone(*c.ReplaceAll), ValidateLabels(*c.ReplaceAll)
	}
	next := make(map[string]string, len(current)+len(c.Set))
	maps.Copy(next, current)
	for _, key := range c.Remove {
		if !validLabelKey(key) {
			return nil, invalid("labels."+key, "has an invalid key")
		}
		if _, ok := c.Set[key]; ok {
			return nil, invalid("labels."+key, "cannot be set and removed together")
		}
		delete(next, key)
	}
	maps.Copy(next, c.Set)
	return next, ValidateLabels(next)
}

type LabelSelector struct {
	Key   string
	Value *string
}

func ParseLabelSelectors(raw []string) ([]LabelSelector, error) {
	if len(raw) > 64 {
		return nil, invalid("label", "allows at most 64 conditions")
	}
	result := make([]LabelSelector, 0, len(raw))
	for _, condition := range raw {
		key, value, equal := strings.Cut(condition, "=")
		if err := ValidateLabels(map[string]string{key: value}); err != nil {
			return nil, err
		}
		selector := LabelSelector{Key: key}
		if equal {
			selector.Value = &value
		}
		result = append(result, selector)
	}
	return result, nil
}

func MatchLabels(labels map[string]string, selectors []LabelSelector) bool {
	return !slices.ContainsFunc(selectors, func(s LabelSelector) bool {
		v, ok := labels[s.Key]
		return !ok || s.Value != nil && *s.Value != v
	})
}
