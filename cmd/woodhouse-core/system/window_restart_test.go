package system

import (
	"context"
	"path/filepath"
	"testing"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/yamlfile"
	"google.golang.org/protobuf/proto"
)

// A window saved over the API is still reported as saved by a core started
// again on the same config file.
func TestUpdateWindowSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "woodhouse.yaml")
	previousPath, previousConfig := config.Path(), config.LoadedConfig
	t.Cleanup(func() {
		config.SetPath(previousPath)
		config.LoadedConfig = previousConfig
	})

	// start loads the config the way main does and returns a new service.
	start := func() *Service {
		t.Helper()
		config.LoadedConfig = previousConfig
		config.SetPath(path)
		if err := yamlfile.LoadFile(&config.LoadedConfig, path); err != nil {
			t.Fatal(err)
		}
		if err := config.LoadedConfig.Verify(); err != nil {
			t.Fatal(err)
		}
		if config.LoadedConfig.Changed {
			if err := config.Save(); err != nil {
				t.Fatal(err)
			}
		}
		return New(nil)
	}

	ctx := context.Background()
	for _, want := range []*clientsapi.UpdateWindow{
		{StartMinute: 23 * 60, EndMinute: 60, TimeZone: "Europe/London"},
		// The default times with no zone are still a saved window.
		{StartMinute: 2 * 60, EndMinute: 5 * 60},
	} {
		if _, err := start().SetUpdateWindow(ctx, &clientsapi.SetUpdateWindowRequest{Window: want}); err != nil {
			t.Fatal(err)
		}
		// Twice, so a save made while loading cannot lose it either.
		start()
		got, err := start().GetUpdateWindow(ctx, &clientsapi.GetUpdateWindowRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if !got.GetConfigured() || !proto.Equal(got.GetWindow(), want) {
			t.Errorf("after a restart: configured %t, window %v, want %v", got.GetConfigured(), got.GetWindow(), want)
		}
	}
}
