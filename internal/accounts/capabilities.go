package accounts

import "sandbox-platform/internal/registry"

type Capabilities struct {
	Kind                string   `json:"kind"`
	Provider            string   `json:"provider"`
	AuthTypes           []string `json:"auth_types"`
	GuestLogin          string   `json:"guest_login"`
	BrowserLogin        string   `json:"browser_login"`
	Refresh             string   `json:"refresh"`
	ManagedUse          string   `json:"managed_use"`
	ManagedSubscription string   `json:"managed_subscription,omitempty"`
	ReasonCode          string   `json:"reason_code,omitempty"`
	Message             string   `json:"message,omitempty"`
}

func (s *Service) Capabilities(kind, provider string) (Capabilities, error) {
	if !ValidProvider(kind, provider) {
		return Capabilities{}, registry.ErrInvalid
	}
	out := Capabilities{Kind: kind, Provider: provider, GuestLogin: "native", BrowserLogin: "guest", Refresh: "reauthenticate"}
	if kind == Model {
		out.AuthTypes = []string{APIKey}
		out.ManagedUse, out.ManagedSubscription = "guest_runtime_required", "unsupported"
		switch provider {
		case "codex":
			out.Message = "Managed API keys use a private Codex profile and require the supported Guest CLI."
		case "claude":
			out.ManagedSubscription = "guest_only"
			out.Message = "Managed API keys require the official Claude Agent SDK bridge. Claude.ai subscription sign-in is available through the native Guest client."
		case "antigravity":
			out.ManagedSubscription = "guest_only"
			out.Message = "Managed Gemini API keys require the Antigravity ACP bridge. Native Guest sign-in uses the provider's local credential store."
		}
		return out, nil
	}
	out.AuthTypes = []string{PersonalToken}
	out.ManagedUse = "guest_relay_required"
	out.BrowserLogin = "configuration_required"
	out.ReasonCode = "ACCOUNT_CONFIGURATION_REQUIRED"
	out.Message = ErrPrerequisite.Error()
	if s.github != nil {
		if _, err := s.github.start("", ""); err == nil {
			out.AuthTypes = append(out.AuthTypes, OAuth)
			out.BrowserLogin = "configured"
			out.Refresh = "provider_issued_refresh_token"
			out.ReasonCode = ""
			out.Message = ""
		}
	}
	return out, nil
}
