package snapshots

import "encoding/json"

func (s *Snapshot) readManagedAutomations() {
	var capture struct {
		Managed     bool `json:"managed_automations"`
		Count       *int `json:"captured_automations"`
		Definitions int  `json:"automation_definition_count"`
	}
	err := json.Unmarshal(s.Manifest, &capture)
	if err == nil && capture.Definitions > 0 {
		s.ManagedAutomations = true
		s.CapturedAutomations = &capture.Definitions
		return
	}
	s.ManagedAutomations = capture.Managed
	if err == nil && capture.Managed && capture.Count != nil && *capture.Count >= 0 {
		s.CapturedAutomations = capture.Count
	}
}
