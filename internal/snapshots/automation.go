package snapshots

import "encoding/json"

func (s *Snapshot) readManagedAutomations() {
	var capture struct {
		Managed bool `json:"managed_automations"`
		Count   *int `json:"captured_automations"`
	}
	err := json.Unmarshal(s.Manifest, &capture)
	s.ManagedAutomations = capture.Managed
	if err == nil && capture.Managed && capture.Count != nil && *capture.Count >= 0 {
		s.CapturedAutomations = capture.Count
	}
}
