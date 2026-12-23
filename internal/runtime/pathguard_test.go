package runtime

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ssh-remote-mcp/pkg/protocol"
)

func TestPathGuardContainmentAndSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "file.txt"), []byte("ok"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600))
	require.NoError(t, os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "escape-file")))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "escape-dir")))

	guard, err := NewPathGuard([]string{root})
	require.NoError(t, err)

	resolved, err := guard.Resolve(filepath.Join(root, "sub", "..", "sub", "file.txt"), true)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "sub", "file.txt"), resolved)

	// Path that does not exist yet inside the root is allowed when mustExist is false.
	newPath := filepath.Join(root, "sub", "new.txt")
	resolved, err = guard.Resolve(newPath, false)
	require.NoError(t, err)
	require.Equal(t, newPath, resolved)
	_, err = guard.Resolve(newPath, true)
	require.Error(t, err)
	require.Equal(t, protocol.CodeToolExecutionFailed, protocol.ErrorCode(err))

	// Outside the root is denied.
	_, err = guard.Resolve(filepath.Join(outside, "secret.txt"), true)
	require.Error(t, err)
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))
	_, err = guard.Resolve("/etc/passwd", true)
	require.Error(t, err)

	// Symlink pointing outside is denied even though the string prefix matches.
	_, err = guard.Resolve(filepath.Join(root, "escape-file"), true)
	require.Error(t, err)
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))

	// A not-yet-existing file under a symlinked directory is denied too.
	_, err = guard.Resolve(filepath.Join(root, "escape-dir", "new-file.txt"), false)
	require.Error(t, err)
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))

	// Symlink staying inside the root is allowed.
	require.NoError(t, os.Symlink(filepath.Join(root, "sub", "file.txt"), filepath.Join(root, "inside-link")))
	resolved, err = guard.Resolve(filepath.Join(root, "inside-link"), true)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "sub", "file.txt"), resolved)

	// Relative paths and empty paths are rejected.
	_, err = guard.Resolve("relative/file", true)
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
	_, err = guard.Resolve("", true)
	require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))

	// Prefix trick: /root2 must not match /root.
	sibling := root + "2"
	require.NoError(t, os.MkdirAll(sibling, 0o755))
	_, err = guard.Resolve(sibling, true)
	require.Error(t, err)
	require.Equal(t, protocol.CodePermissionDenied, protocol.ErrorCode(err))

	_, err = NewPathGuard([]string{"relative-root"})
	require.Error(t, err)
}

func TestPathGuardUnrestrictedRoot(t *testing.T) {
	guard, err := NewPathGuard([]string{"/"})
	require.NoError(t, err)
	_, err = guard.Resolve("/etc/passwd", true)
	require.NoError(t, err)
}

func TestValidateArgs(t *testing.T) {
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"name":{"type":"string","minLength":2,"maxLength":5},
			"count":{"type":"integer","minimum":1,"maximum":10},
			"ratio":{"type":"number"},
			"flag":{"type":"boolean"},
			"mode":{"type":"string","enum":["a","b"]},
			"tags":{"type":"array","items":{"type":"string"},"maxItems":2},
			"nested":{"type":"object","properties":{"x":{"type":"integer"}},"required":["x"],"additionalProperties":false}
		},
		"required":["name"],
		"additionalProperties":false
	}`)
	cases := []struct {
		name    string
		args    string
		wantErr bool
	}{
		{"valid", `{"name":"abc","count":3,"ratio":1.5,"flag":true,"mode":"a","tags":["x","y"],"nested":{"x":1}}`, false},
		{"empty object", `{}`, true},
		{"missing required", `{"count":1}`, true},
		{"wrong type", `{"name":123}`, true},
		{"too short", `{"name":"a"}`, true},
		{"too long", `{"name":"abcdef"}`, true},
		{"unknown key", `{"name":"abc","extra":1}`, true},
		{"float for integer", `{"name":"abc","count":1.5}`, true},
		{"integer as float value", `{"name":"abc","count":2.0}`, false},
		{"below minimum", `{"name":"abc","count":0}`, true},
		{"above maximum", `{"name":"abc","count":11}`, true},
		{"bad enum", `{"name":"abc","mode":"c"}`, true},
		{"array item type", `{"name":"abc","tags":["x",1]}`, true},
		{"array too long", `{"name":"abc","tags":["x","y","z"]}`, true},
		{"nested missing", `{"name":"abc","nested":{}}`, true},
		{"nested bad type", `{"name":"abc","nested":{"x":"no"}}`, true},
		{"nested unknown", `{"name":"abc","nested":{"x":1,"y":2}}`, true},
		{"invalid json", `{`, true},
		{"empty args", ``, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateArgs(schema, json.RawMessage(tc.args))
			if tc.wantErr {
				require.Error(t, err)
				require.Equal(t, protocol.CodeInvalidArgument, protocol.ErrorCode(err))
			} else {
				require.NoError(t, err)
			}
		})
	}
}
