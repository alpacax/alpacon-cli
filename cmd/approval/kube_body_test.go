package approval

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	approvalapi "github.com/alpacax/alpacon-cli/api/approval"
	"github.com/alpacax/alpacon-cli/utils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFoldKubeBody(t *testing.T) {
	t.Parallel()
	large := strings.Repeat("x", 257)
	limit := strings.Repeat("y", 256)
	escaped := strings.Repeat(`\u003c`, 43)
	const key = `"kubectl.kubernetes.io/last-applied-configuration"`
	const pointerKey = "kubectl.kubernetes.io~1last-applied-configuration"
	const marker = "<folded: 257 bytes>"
	annotation := key + `:"` + large + `"`
	foldedAnnotation := key + `:"` + marker + `"`
	const metadataPath = "/metadata/annotations"
	object := `{"metadata":{"annotations":{` + annotation + `}}}`
	rootPatch := `[{"op":"replace","path":"","value":` + object + `}]`
	patch := `{"op":"replace","path":"` + metadataPath + "/" + pointerKey + `","value":"` + large + `"}`
	const yaml = "metadata:\n  name: web\n"
	const malformed = `{"spec":{"missing":}}`
	tests := []struct {
		name          string
		body          string
		want          string
		folded        int
		unformatted   bool
		duplicateKeys []string
	}{
		{name: "root object annotation", body: object, want: strings.Replace(object, annotation, foldedAnnotation, 1), folded: 1},
		{
			name:   "nested template annotation",
			body:   `{"spec":{"template":` + object + `}}`,
			want:   `{"spec":{"template":` + strings.Replace(object, annotation, foldedAnnotation, 1) + `}}`,
			folded: 1,
		},
		{name: "at the byte limit", body: `{"metadata":{"annotations":{` + key + `:"` + limit + `"}}}`},
		{name: "another annotation", body: `{"metadata":{"annotations":{"nginx.ingress.kubernetes.io/configuration-snippet":"` + large + `"}}}`},
		{name: "annotation with a nonstring value", body: `{"metadata":{"annotations":{` + key + `:{"field":"` + large + `"}}}}`},
		{name: "spec annotations", body: `{"spec":{"annotations":{` + annotation + `}}}`},
		{name: "top level annotations", body: `{"annotations":{` + annotation + `}}`},
		{name: "array index breaks the annotation path", body: `{"metadata":{"annotations":[{` + annotation + `}]}}`},
		{
			name:   "patch string value",
			body:   "[" + patch + "]",
			want:   "[" + strings.Replace(patch, large, marker, 1) + "]",
			folded: 1,
		},
		{
			name:   "patch annotations before path",
			body:   `[{"value":{` + annotation + `,"keep":"` + large + `"},"path":"/metadata/annotations","op":"add"}]`,
			want:   `[{"value":{` + foldedAnnotation + `,"keep":"` + large + `"},"path":"/metadata/annotations","op":"add"}]`,
			folded: 1,
		},
		{
			name:   "patch metadata object",
			body:   `[{"op":"add","path":"/metadata","value":{"annotations":{` + annotation + `}}}]`,
			want:   `[{"op":"add","path":"/metadata","value":{"annotations":{` + foldedAnnotation + `}}}]`,
			folded: 1,
		},
		{
			name:   "patch replacing root with a large annotation",
			body:   rootPatch,
			want:   strings.Replace(rootPatch, annotation, foldedAnnotation, 1),
			folded: 1,
		},
		{name: "patch replacing root with a small annotation", body: strings.Replace(rootPatch, large, "short", 1)},
		{
			name:   "patch nested template annotations",
			body:   `[{"op":"add","path":"/spec/template/metadata/annotations","value":{` + annotation + `}}]`,
			want:   `[{"op":"add","path":"/spec/template/metadata/annotations","value":{` + foldedAnnotation + `}}]`,
			folded: 1,
		},
		{
			name:   "patch with multiple spans in source order",
			body:   `[{"op":"add","value":[` + object + "," + object + `],"path":"/items"},` + patch + "]",
			want:   `[{"op":"add","value":[` + strings.ReplaceAll(object+","+object, annotation, foldedAnnotation) + `],"path":"/items"},` + strings.Replace(patch, large, marker, 1) + "]",
			folded: 3,
		},
		{name: "patch data annotations", body: `[{"op":"add","path":"/data/annotations","value":{` + annotation + `}}]`},
		{name: "patch spec annotations", body: `[{"op":"add","path":"/spec/annotations","value":{` + annotation + `}}]`},
		{name: "patch escaped tilde cannot look like slash", body: strings.Replace("["+patch+"]", "~1", "~01", 1)},
		{name: "patch malformed pointer", body: strings.Replace("["+patch+"]", "/metadata", "/~2/metadata", 1)},
		{name: "copy from annotations disables all folds", body: "[" + patch + `,{"from":"/metadata/annotations","op":"copy","path":"/spec/test"},` + patch + "]"},
		{name: "move from annotations disables all folds", body: `[{"path":"/data/test","op":"move","from":"/metadata/annotations/` + pointerKey + `"},` + patch + "]"},
		{name: "copy from a parent path disables all folds", body: "[" + patch + `,{"op":"copy","from":"/metadata","path":"/x"}]`},
		{name: "copy from an unrelated path disables all folds", body: "[" + patch + `,{"op":"copy","from":"/data/annotations~1key","path":"/data/test"}]`},
		{
			name:          "duplicate keys across nested objects in first repeat order",
			body:          `{"z":0,"array":[{"a":1,"\u0061":2,"a":3},{"a":4,"a":5}],"z":1,"only":0,"other":{"only":1}}`,
			duplicateKeys: []string{"a", "z"},
		},
		{
			name:          "duplicate patch path leaves value visible",
			body:          "[" + strings.Replace(patch, `"op":"replace"`, `"op":"replace","path":"/data/config"`, 1) + "]",
			duplicateKeys: []string{"path"},
		},
		{
			name:   "preserve escapes numbers and key order",
			body:   `{"z":"\u003c","metadata":{"annotations":{` + key + `:"` + escaped + `","short":"\u003c"}},"a":"\/","n":1e+09}` + " \r\n\n",
			want:   `{"z":"\u003c","metadata":{"annotations":{` + key + `:"<folded: 258 bytes>","short":"\u003c"}},"a":"\/","n":1e+09}`,
			folded: 1,
		},
		{name: "yaml is unchanged", body: yaml, unformatted: true},
		{name: "empty body is unchanged", unformatted: true},
		{name: "invalid json is unchanged", body: malformed, unformatted: true},
		{name: "trailing input leaves json unchanged", body: object + " true", unformatted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			want := tt.want
			if want == "" {
				want = tt.body
			}
			if !tt.unformatted {
				var indented bytes.Buffer
				require.NoError(t, json.Indent(&indented, []byte(want), "", "  "))
				want = indented.String()
			}

			got := foldKubeBody(tt.body)

			assert.Equal(t, !tt.unformatted, got.formatted)
			assert.Equal(t, tt.folded, got.folded)
			assert.Equal(t, want, got.body)
			assert.Equal(t, tt.duplicateKeys, got.duplicateKeys)
		})
	}
}

func TestEscapeInvisibleJSONRunes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "zero width joiner", body: "\"\u200d\"", want: `"\u200d"`},
		{name: "right to left override", body: "\"\u202e\"", want: `"\u202e"`},
		{name: "supplementary format rune", body: "\"\U000e0041\"", want: `"\udb40\udc41"`},
		{name: "C1 control", body: "\"\u0085\"", want: `"\u0085"`},
		{name: "DEL", body: "\"\u007f\"", want: `"\u007f"`},
		{name: "indentation newlines", body: "[\n  1\n]", want: "[\n  1\n]"},
		{name: "printable text", body: `"role 한"`, want: `"role 한"`},
		{name: "invalid UTF-8", body: "\"\xff\"", want: "\"\xff\""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, escapeInvisibleJSONRunes(tt.body))
		})
	}
}

func TestWriteKubeBody(t *testing.T) {
	t.Parallel()
	const body = "first\r\n\t\x1b[31msecond\x1b[0m"
	tests := []struct {
		name     string
		body     string
		terminal bool
		color    bool
		want     string
		warning  string
	}{
		{name: "terminal removes escapes and adds newline", body: body, terminal: true, want: "first\n\tsecond\n", warning: "Warning: " + scriptAlteredWarning + "\n" + saveHint},
		{name: "terminal warning follows stderr color", body: body, terminal: true, color: true, want: "first\n\tsecond\n", warning: "\x1b[1m\x1b[33mWarning\x1b[0m: " + scriptAlteredWarning + "\n" + saveHint},
		{name: "terminal names the redirect for CRLF alone", body: "first\r\n", terminal: true, want: "first\n", warning: saveHint},
		{name: "terminal keeps clean text without a hint", body: "spec:\n  replicas: 3\n", terminal: true, want: "spec:\n  replicas: 3\n"},
		{name: "terminal adds the final newline without a hint", body: `{"a":1}`, terminal: true, want: "{\"a\":1}\n"},
		{name: "redirected output is unchanged", body: body, want: body},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ios, out, errOut := utils.TestIOStreams()
			ios.ColorEnabled = tt.color

			require.NoError(t, writeKubeBody(ios, kubeApprovalID, tt.body, tt.terminal))

			assert.Equal(t, tt.want, out.String())
			assert.Equal(t, tt.warning, errOut.String())
		})
	}
}

func TestDiffersFromSent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		shown, sent string
		want        bool
	}{
		{name: "identical", shown: "a\n", sent: "a\n"},
		{name: "only the final newline added", shown: "a", sent: "a"},
		{name: "final newline trimmed", shown: "a", sent: "a\n"},
		{name: "final newline only in the shown text", shown: "a\n", sent: "a"},
		{name: "empty shown text for a newline", shown: "", sent: "\n"},
		{name: "one byte longer than the shown text", shown: "a", sent: "ab", want: true},
		{name: "two trailing newlines trimmed", shown: "a", sent: "a\n\n", want: true},
		{name: "CRLF folded", shown: "a\nb", sent: "a\r\nb", want: true},
		{name: "characters removed", shown: "ab", sent: "a\x1bb", want: true},
		{name: "empty body", shown: "", sent: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, differsFromSent(tt.shown, tt.sent))
		})
	}
}

func TestRejectsRepeatedKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		verb  string
		query map[string][]string
		want  bool
	}{
		{name: "absent", verb: "patch"},
		{name: "warn", verb: "patch", query: map[string][]string{"fieldValidation": {"Warn"}}},
		{name: "ignore", verb: "create", query: map[string][]string{"fieldValidation": {"Ignore"}}},
		{name: "strict create", verb: "create", query: map[string][]string{"fieldValidation": {"Strict"}}, want: true},
		{name: "strict update", verb: "update", query: map[string][]string{"fieldValidation": {"Strict"}}, want: true},
		{name: "strict patch", verb: "patch", query: map[string][]string{"fieldValidation": {"Strict"}}, want: true},
		{name: "strict delete", verb: "delete", query: map[string][]string{"fieldValidation": {"Strict"}}},
		{name: "strict deletecollection", verb: "deletecollection", query: map[string][]string{"fieldValidation": {"Strict"}}},
		{name: "first value wins", verb: "patch", query: map[string][]string{"fieldValidation": {"Warn", "Strict"}}},
		{name: "first value strict", verb: "patch", query: map[string][]string{"fieldValidation": {"Strict", "Warn"}}, want: true},
		{name: "lowercase is not strict", verb: "patch", query: map[string][]string{"fieldValidation": {"strict"}}},
		{name: "empty value list", verb: "patch", query: map[string][]string{"fieldValidation": {}}},
		{name: "read verb", verb: "get", query: map[string][]string{"fieldValidation": {"Strict"}}},
		{name: "missing verb", query: map[string][]string{"fieldValidation": {"Strict"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, rejectsRepeatedKeys(&approvalapi.KubeRequest{Verb: tt.verb, Query: tt.query}))
		})
	}
}
