package models

// =============================================================================
// ESSENTIAL PROCESS:
// Defines configuration capability schemas and boolean normalization helpers
// parsed from distributed-config AppConfig for Tele-Remote.
//
// DATA FLOW:
// 1. AppConfig.Config.GetCapability("tele_remote", &tr) populates TeleRemoteCap.
// 2. ParseCapBool normalizes mixed YAML bool/string TLS flags on the cold path.
//
// KEY PARAMETERS:
// - TeleRemoteCap: Telegram bot token/chat_id, allowed users, gRPC bind settings,
//   burst rate-limit threshold, and TLS/mTLS + auth_token security policy fields.
// =============================================================================

import (
	"strings"
)

// -----------------------------------------------------------------------------

// TeleRemoteCap matches the shared fleet capability for tele-remote.
type TeleRemoteCap struct {
	Token        string      `json:"token"`
	ChatID       string      `json:"chat_id"`
	AllowedUsers string      `json:"allowed_users"`
	URL          string      `json:"url"`
	IP           string      `json:"ip"`
	Port         string      `json:"port"`
	BurstLimit   int         `json:"burst_limit"`
	TLSEnabled   interface{} `json:"tls_enabled"`
	TLSMode      string      `json:"tls_mode"`
	AuthToken    string      `json:"auth_token"`
}

// -----------------------------------------------------------------------------

// ParseCapBool converts boolean or string capability values ("true", "1") into a strict bool.
func ParseCapBool(val interface{}) bool {
	switch v := val.(type) {
	case bool:
		return v
	case string:
		trimmed := strings.TrimSpace(v)
		return strings.EqualFold(trimmed, "true") || trimmed == "1"
	default:
		return false
	}
}
