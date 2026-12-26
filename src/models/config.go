package models

// =============================================================================
// ESSENTIAL PROCESS:
// Defines configuration capability schemas and normalization helpers parsed from
// distributed-config AppConfig for Tele-Remote, supporting YAML string-typed
// scalars emitted by distributed-config's ProcessNode alongside JSON natives.
//
// DATA FLOW:
// 1. AppConfig.Config.GetCapability("tele_remote", &tr) populates TeleRemoteCap.
// 2. TeleRemoteCap.UnmarshalJSON parses integer or string burst_limit values.
// 3. ParseCapBool normalizes mixed YAML bool/string TLS flags on the cold path.
//
// KEY PARAMETERS:
// - TeleRemoteCap: Telegram bot token/chat_id, allowed users, gRPC bind settings,
//   burst rate-limit threshold, and TLS/mTLS + auth_token security policy fields.
// =============================================================================

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// -----------------------------------------------------------------------------

// TeleRemoteCap matches the shared fleet capability for tele-remote.
type TeleRemoteCap struct {
	Token          string      `json:"token"`
	ChatID         string      `json:"chat_id"`
	AllowedUsers   string      `json:"allowed_users"`
	URL            string      `json:"url"`
	IP             string      `json:"ip"`
	Port           string      `json:"port"`
	BurstLimit     int         `json:"burst_limit"`
	TLSEnabled     interface{} `json:"tls_enabled"`
	TLSMode        string      `json:"tls_mode"`
	AuthToken      string      `json:"auth_token"`
	PollingEnabled interface{} `json:"polling_enabled"`
}

// -----------------------------------------------------------------------------

// ParseCapInt converts JSON integer or YAML-expanded string values into a strict int.
func ParseCapInt(raw json.RawMessage) (int, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, nil
	}
	var num int
	if err := json.Unmarshal(raw, &num); err == nil {
		return num, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return 0, nil
		}
		parsed, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("invalid integer value %q: %w", s, err)
		}
		return parsed, nil
	}
	return 0, fmt.Errorf("unsupported integer JSON value %s", trimmed)
}

// -----------------------------------------------------------------------------

// UnmarshalJSON decodes TeleRemoteCap while tolerating string-encoded integers
// produced by distributed-config's YAML ProcessNode (e.g. burst_limit: "60").
func (t *TeleRemoteCap) UnmarshalJSON(data []byte) error {
	var raw struct {
		Token          string          `json:"token"`
		ChatID         string          `json:"chat_id"`
		AllowedUsers   string          `json:"allowed_users"`
		URL            string          `json:"url"`
		IP             string          `json:"ip"`
		Port           string          `json:"port"`
		BurstLimit     json.RawMessage `json:"burst_limit"`
		TLSEnabled     interface{}     `json:"tls_enabled"`
		TLSMode        string          `json:"tls_mode"`
		AuthToken      string          `json:"auth_token"`
		PollingEnabled interface{}     `json:"polling_enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	burstLimit, err := ParseCapInt(raw.BurstLimit)
	if err != nil {
		return fmt.Errorf("invalid tele_remote.burst_limit: %w", err)
	}
	t.Token = raw.Token
	t.ChatID = raw.ChatID
	t.AllowedUsers = raw.AllowedUsers
	t.URL = raw.URL
	t.IP = raw.IP
	t.Port = raw.Port
	t.BurstLimit = burstLimit
	t.TLSEnabled = raw.TLSEnabled
	t.TLSMode = raw.TLSMode
	t.AuthToken = raw.AuthToken
	t.PollingEnabled = raw.PollingEnabled
	return nil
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

// -----------------------------------------------------------------------------

// ParseCapBoolDefaultTrue converts optional boolean or string capability flags,
// defaulting to true when omitted or empty while honoring explicit false/0/no.
func ParseCapBoolDefaultTrue(val interface{}) bool {
	if val == nil {
		return true
	}
	switch v := val.(type) {
	case bool:
		return v
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return true
		}
		if strings.EqualFold(trimmed, "false") || trimmed == "0" || strings.EqualFold(trimmed, "no") {
			return false
		}
		return true
	default:
		return true
	}
}
