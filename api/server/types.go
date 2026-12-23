package server

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alpacax/alpacon-cli/utils"
)

type ServerAttributes struct {
	ID        string     `json:"id" table:"-"`
	Name      string     `json:"name"`
	IP        string     `json:"ip" table:"IP"`
	OS        string     `json:"os" table:"OS"`
	Platform  string     `json:"platform" table:"-"`
	Connected bool       `json:"connected"`
	Tags      ServerTags `json:"-"`
}

// ServerTags formats a bounded preview for the server table.
type ServerTags map[string]string

func (tags ServerTags) String() string {
	if len(tags) == 0 {
		return "-"
	}
	var user, cloud []string
	for key := range tags {
		if strings.HasPrefix(key, "cloud:") {
			cloud = append(cloud, key)
		} else {
			user = append(user, key)
		}
	}
	slices.Sort(user)
	slices.Sort(cloud)
	keys := append(user, cloud...)
	width := 40
	if len(keys) > 1 {
		width = 17
	}
	var pairs []string
	for _, key := range keys[:min(2, len(keys))] {
		k := shortenTag(utils.SanitizeTerminalText(key), width-2)
		v := utils.SanitizeTerminalText(tags[key])
		room := width - len([]rune(k)) - 1
		switch {
		case !strings.ContainsAny(v, " ,\"\\"):
			v = shortenTag(v, room)
		case room < 3:
			v = "…"
		default:
			quoted := strconv.Quote(v)
			v = `"` + shortenTag(quoted[1:len(quoted)-1], room-2) + `"`
		}
		pairs = append(pairs, k+"="+v)
	}
	summary := strings.Join(pairs, ", ")
	if len(keys) > len(pairs) {
		summary += fmt.Sprintf(" +%d", len(keys)-len(pairs))
	}
	return summary
}

func shortenTag(s string, width int) string {
	runes := []rune(s)
	if len(runes) > width {
		return string(runes[:width-1]) + "…"
	}
	return s
}

// RegistrationTokenRequest is used to create a new server registration token.
// ExpiresAt is an RFC3339 timestamp; omitted, the server assigns the workspace maximum.
type RegistrationTokenRequest struct {
	Name          string   `json:"name"`
	AllowedGroups []string `json:"allowed_groups,omitempty"`
	ExpiresAt     *string  `json:"expires_at,omitempty"`
}

// RegistrationTokenCreatedResponse holds the result after creating a server registration token.
// The Key field is only returned once at creation time.
type RegistrationTokenCreatedResponse struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	AllowedGroups []string `json:"allowed_groups"`
	Key           string   `json:"key"`
	ExpiresAt     *string  `json:"expires_at"`
	AddedAt       string   `json:"added_at"`
}

// RegistrationTokenDetails is used when listing or looking up existing tokens.
// The Key field is not included—it is only available at creation time.
type RegistrationTokenDetails struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	AllowedGroups []string `json:"allowed_groups"`
	Enabled       bool     `json:"enabled"`
	ExpiresAt     *string  `json:"expires_at"`
	AddedAt       string   `json:"added_at"`
}

// RegistrationTokenAttributes is the 'server token ls' row. AllowedGroups joins group names, or
// the UUIDs left unresolved; a token without ExpiresAt shows "never" in a table and null in JSON.
type RegistrationTokenAttributes struct {
	Name          string          `json:"name"`
	AllowedGroups string          `json:"allowed_groups" table:"Allowed Groups"`
	ExpiresAt     utils.Timestamp `json:"expires_at" table:"Expires At"`
	Enabled       bool            `json:"enabled"`
}

// RegistrationMethodGuideRequest is the request body for the guide API.
type RegistrationMethodGuideRequest struct {
	Platform          string `json:"platform"`
	ServerName        string `json:"server_name,omitempty"`
	RegistrationToken string `json:"registration_token,omitempty"`
}

// RegistrationGuideMeta holds the fields shared by every registration method guide response.
// Embedded into method-specific response types so JSON output stays flat on the wire.
type RegistrationGuideMeta struct {
	MethodID         string  `json:"method_id"`
	Platform         string  `json:"platform"`
	PlatformLabel    string  `json:"platform_label"`
	AlpaconURL       string  `json:"alpacon_url"`
	ServerName       string  `json:"server_name"`
	PackageProxy     *string `json:"package_proxy"`
	AllowSudoWithMFA bool    `json:"allow_sudo_with_mfa"`
}

// RegistrationMethodGuideJSONResponse is the structured JSON response from the guide API.
type RegistrationMethodGuideJSONResponse struct {
	RegistrationGuideMeta
	TokenKey        string   `json:"token_key"`
	InstallCommands []string `json:"install_commands"`
	RegisterCommand string   `json:"register_command"`
}

// AnsibleGuideJSONResponse is the structured JSON response from the Ansible registration method guide API.
type AnsibleGuideJSONResponse struct {
	RegistrationGuideMeta
	RegistrationToken string `json:"registration_token"`
	CollectionInstall string `json:"collection_install"`
	RunCommandQuick   string `json:"run_command_quick"`
	InventorySnippet  string `json:"inventory_snippet"`
	PlaybookSnippet   string `json:"playbook_snippet"`
	RunCommandCustom  string `json:"run_command_custom"`
}

// serverActionRequest is the actions-endpoint body; Force overrides the busy guard.
type serverActionRequest struct {
	Action string `json:"action"`
	Force  bool   `json:"force"`
}

type ServerDetails struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	RemoteIP         string    `json:"remote_ip"`
	IsConnected      bool      `json:"is_connected"`
	Commissioned     bool      `json:"commissioned"`
	Starred          bool      `json:"starred"`
	CPUPhysicalCores int       `json:"cpu_physical_cores"`
	CPULogicalCores  int       `json:"cpu_logical_cores"`
	CPUType          string    `json:"cpu_type"`
	PhysicalMemory   int64     `json:"physical_memory"`
	OSName           string    `json:"os_name"`
	OSVersion        string    `json:"os_version"`
	Platform         string    `json:"platform"`
	Load             float64   `json:"load"`
	BootTime         time.Time `json:"boot_time"`
	Groups           []string  `json:"groups"`
}

// ServerRef is a resolved server: its ID and the platform its Alpamon registered with.
type ServerRef struct {
	ID       string
	Platform string
}

// Windows reports whether the server's paths follow Windows rules.
func (s ServerRef) Windows() bool { return s.Platform == "windows" }
