package kube

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKubePromptsReturnClosedInput(t *testing.T) {
	for _, name := range []string{"scopes", "duration"} {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(os.DevNull)
			require.NoError(t, err)
			saved := os.Stdin
			os.Stdin = f
			t.Cleanup(func() { os.Stdin = saved; _ = f.Close() })
			if name == "scopes" {
				_, err = promptKubeScopes(utils.Stdio)
			} else {
				_, err = promptDuration(utils.Stdio)
			}
			var exitErr *utils.ExitError
			require.ErrorAs(t, err, &exitErr)
			require.EqualError(t, err, "No input received.")
			assert.Equal(t, 1, exitErr.Code)
		})
	}
}

// The scope prompt offers read, read and write, and each with pod access, and
// takes a typed list too; anything else asks again.
func TestPromptKubeScopesOffersReadAndWrite(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		want        []string
		wantWarning string
	}{
		{name: "read only", input: "1\n", want: []string{"kube_read"}},
		{name: "read and write", input: "2\n", want: []string{"kube_read", "kube_write"}},
		{name: "read and pod access", input: "3\n", want: []string{"kube_read", "kube_exec"}},
		{name: "read write and pod access", input: "4\n", want: []string{"kube_read", "kube_write", "kube_exec"}},
		{name: "typed kube_write", input: "kube_write\n", want: []string{"kube_read", "kube_write"}},
		{name: "out of range then a choice", input: "5\n2\n", want: []string{"kube_read", "kube_write"}, wantWarning: "Enter a number from 1 to 4, or scopes such as kube_read,kube_write."},
		{name: "the read scope's former name then a choice", input: "kube\n1\n", want: []string{"kube_read"}, wantWarning: "the kube scope is now kube_read; use kube_read instead."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "stdin")
			require.NoError(t, os.WriteFile(path, []byte(tt.input), 0o600))
			f, err := os.Open(path)
			require.NoError(t, err)
			saved := os.Stdin
			os.Stdin = f
			t.Cleanup(func() { os.Stdin = saved; _ = f.Close() })
			ios, _, errOut := utils.TestIOStreams()

			got, err := promptKubeScopes(ios)

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Contains(t, errOut.String(), "kube_read,kube_write,kube_exec   Kubernetes read, write and Pod access")
			if tt.wantWarning != "" {
				assert.Contains(t, errOut.String(), tt.wantWarning)
			}
		})
	}
}
