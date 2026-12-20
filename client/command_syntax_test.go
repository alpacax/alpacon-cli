package client

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCommandSyntaxHints(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, body, want string }{
		{"file with mixed errors", `{"command_pattern":["Legacy text."],"field_errors":{
			"entries.2.command_pattern":[{"code":"invalid","message":"Invalid input.","syntax_hint":"Use one command."}],
			"entries.0.command_pattern":[{"code":"acl_command_unsupported_syntax","message":"Invalid input.","syntax_hint":"Use one line."}],
			"entries.1.username":[{"code":"required","message":"Required."}]}}`,
			"entries.0.command_pattern: Use one line.; entries.1.username: Required.; entries.2.command_pattern: Use one command."},
		{"distinct hints per field", `{"field_errors":{
			"entries.0.command_pattern":[
				{"code":"invalid","message":"Invalid input.","syntax_hint":"Use one command."},
				{"code":"acl_command_unsupported_syntax","message":"Invalid input.","syntax_hint":"Use one line."},
				{"code":"invalid","message":"Invalid input.","syntax_hint":"Use one command."}],
			"entries.1.command_pattern":[{"code":"invalid","message":"Invalid input.","syntax_hint":"Use one command."}]}}`,
			"entries.0.command_pattern: Use one command.; entries.0.command_pattern: Use one line.; entries.1.command_pattern: Use one command."},
		{"single pattern", `{"field_errors":{"command_pattern":[{"code":"invalid","message":"Use one command.","syntax_hint":"Use one command."}]}}`,
			"command_pattern: Use one command."},
		{"token command", `{"detail":"Invalid input.","field_errors":{"command":[{"code":"acl_command_not_allowed","message":"Invalid input.","syntax_hint":"Use one line."}]}}`,
			"command: Use one line."},
		{"token batch", `{"field_errors":{"items.0.command":[{"code":"acl_command_unsupported_syntax","message":"Invalid input.","syntax_hint":"Use one\n line."}]}}`,
			"items.0.command: Use one line."},
		{"unrelated command field", `{"field_errors":{"command":[{"code":"invalid","message":"Invalid input.","syntax_hint":"Unrelated."}]}}`,
			"command: Invalid input."},
		{"older server", `{"field_errors":{"entries.0.command_pattern":[{"code":"invalid","message":"Invalid pattern."}]}}`,
			"entries.0.command_pattern: Invalid pattern."},
		{"legacy array", `{"command_pattern":["Invalid pattern."]}`, "command_pattern: Invalid pattern."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.EqualError(t, parseAPIError([]byte(tt.body), http.StatusBadRequest), tt.want)
		})
	}
}
