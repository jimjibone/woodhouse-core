package installer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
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

// pruneCompanionDevices copies the paths of the companions and device kinds
// the manifest has; nil if there are none.
func pruneCompanionDevices(manifest *wcat.ClientManifest, devices map[string]map[string]string) map[string]map[string]string {
	var out map[string]map[string]string
	for _, comp := range manifest.Companions {
		kept := map[string]string{}
		for _, d := range comp.Permissions.Devices {
			if path := devices[comp.ID][d.Kind]; path != "" {
				kept[d.Kind] = path
			}
		}
		if len(kept) == 0 {
			continue
		}
		if out == nil {
			out = map[string]map[string]string{}
		}
		out[comp.ID] = kept
	}
	return out
}

// mergeCompanionDevices lays the given paths over the stored ones, for the
// companions of manifest: a companion left out keeps its paths, and an empty
// path means none. Paths are not resolved, so that /dev/serial/by-id links
// are kept; see buildCompanion.
func mergeCompanionDevices(manifest *wcat.ClientManifest, stored map[string]map[string]string, given []*clientsapi.CompanionDevices) (map[string]map[string]string, error) {
	merged := pruneCompanionDevices(manifest, stored)
	if merged == nil {
		merged = map[string]map[string]string{}
	}
	seen := map[string]bool{}
	for _, g := range given {
		id := g.GetCompanionId()
		comp := manifestCompanion(manifest, id)
		if comp == nil {
			return nil, &errInvalidConfig{fmt.Sprintf("companion_devices: the client has no companion %q", id)}
		}
		if seen[id] {
			return nil, &errInvalidConfig{fmt.Sprintf("companion_devices: companion %q is listed twice", id)}
		}
		seen[id] = true
		paths, want := g.GetDevicePaths(), comp.Permissions.Devices
		if len(paths) != len(want) {
			return nil, &errInvalidConfig{fmt.Sprintf("companion %q: device_paths has %d entries, it declares %d devices", id, len(paths), len(want))}
		}
		set := map[string]string{}
		for i, path := range paths {
			if path == "" {
				continue
			}
			if !filepath.IsAbs(path) {
				return nil, &errInvalidConfig{fmt.Sprintf("companion %q: device path %q must be absolute", id, path)}
			}
			path = filepath.Clean(path)
			// A path that is not new may be of a device that is unplugged
			// now, which must not hold up other changes.
			if path != stored[id][want[i].Kind] {
				if _, err := os.Stat(path); err != nil {
					return nil, &errInvalidConfig{fmt.Sprintf("companion %q: device path %q: %s", id, path, err)}
				}
			}
			set[want[i].Kind] = path
		}
		merged[id] = set
	}
	// Drops the companions left with no path.
	return pruneCompanionDevices(manifest, merged), nil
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
