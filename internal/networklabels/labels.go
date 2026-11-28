package networklabels

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

var errInvalid = errors.New("expect at most 32 ASCII DNS labels")

var machineNetworkLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Canonical returns sorted, case-folded, distinct network labels.
func Canonical(input []string) ([]string, error) {
	if len(input) > 256 {
		return nil, errInvalid
	}
	networks := make([]string, 0, len(input))
	for _, label := range input {
		// Restrict the input alphabet before case folding.
		for _, c := range label {
			if c > 127 {
				return nil, errInvalid
			}
		}
		label = strings.ToLower(label)
		if !machineNetworkLabel.MatchString(label) {
			return nil, errInvalid
		}
		networks = append(networks, label)
	}
	slices.Sort(networks)
	networks = slices.Compact(networks)
	if len(networks) > 32 {
		return nil, errInvalid
	}
	return networks, nil
}
