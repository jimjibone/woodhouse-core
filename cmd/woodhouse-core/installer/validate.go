package installer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
)

// errInvalidConfig is a problem with the caller's config, not the client.
type errInvalidConfig struct{ msg string }

func (e *errInvalidConfig) Error() string { return e.msg }

// validateConfig checks configJSON against the manifest's config schema and
// returns the config to store: "{}" if it was empty.
func validateConfig(manifest *wcat.ClientManifest, configJSON string) (string, error) {
	if strings.TrimSpace(configJSON) == "" {
		configJSON = "{}"
	}
	trimmed := strings.TrimSpace(configJSON)
	if !json.Valid([]byte(trimmed)) || !strings.HasPrefix(trimmed, "{") {
		return "", &errInvalidConfig{"config_json must be a JSON object"}
	}

	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(manifest.Config))
	if err != nil {
		return "", fmt.Errorf("config schema of %s: %w", manifest.ID, err)
	}
	if err := compiler.AddResource("schema.json", schemaDoc); err != nil {
		return "", fmt.Errorf("config schema of %s: %w", manifest.ID, err)
	}
	schema, err := compiler.Compile("schema.json")
	if err != nil {
		return "", fmt.Errorf("config schema of %s: %w", manifest.ID, err)
	}
	instance, err := jsonschema.UnmarshalJSON(strings.NewReader(trimmed))
	if err != nil {
		return "", &errInvalidConfig{"config_json: " + err.Error()}
	}
	if err := schema.Validate(instance); err != nil {
		return "", &errInvalidConfig{"config_json does not match the config schema: " + err.Error()}
	}
	return trimmed, nil
}

// resolveDevices checks that paths matches the manifest's devices, that each
// path exists, and returns the paths with symlinks resolved.
func resolveDevices(manifest *wcat.ClientManifest, paths []string) ([]string, error) {
	want := len(manifest.Permissions.Devices)
	if len(paths) != want {
		return nil, &errInvalidConfig{fmt.Sprintf("device_paths has %d entries, the client declares %d devices", len(paths), want)}
	}
	resolved := make([]string, 0, len(paths))
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			return nil, &errInvalidConfig{fmt.Sprintf("device path %q must be absolute", path)}
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return nil, &errInvalidConfig{fmt.Sprintf("device path %q: %s", path, err)}
		}
		if _, err := os.Stat(real); err != nil {
			return nil, &errInvalidConfig{fmt.Sprintf("device path %q: %s", path, err)}
		}
		resolved = append(resolved, real)
	}
	return resolved, nil
}

// canonicalConfig returns configJSON re-encoded with sorted keys and no
// whitespace, so equal configs hash equally.
func canonicalConfig(configJSON string) string {
	var v any
	dec := json.NewDecoder(strings.NewReader(configJSON))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return configJSON
	}
	b, err := json.Marshal(v)
	if err != nil {
		return configJSON
	}
	return string(b)
}
