package installer

import (
	"testing"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
)

// The config hashes of clients without companions, recorded before companion
// support. A change here recreates every installed client on a core upgrade.
func TestClientSpecHashGolden(t *testing.T) {
	m := &Manager{instanceID: "0123456789abcdef", runtimeDir: "/run/example", memoryLimit: 256 << 20, pidsLimit: 128}
	for _, test := range []struct {
		name    string
		kind    engine.Kind
		network string
		devices []string
		want    string
	}{
		{"podman host with a device", engine.KindPodman, wcat.NetworkHost, []string{"/dev/null"}, "61a764801d31c54aaf8c8a8e4e9f63d119a1dcf8bec3c869b1168433d4bc74b7"},
		{"docker host with a device", engine.KindDocker, wcat.NetworkHost, []string{"/dev/null"}, "d4940facf7546b48a8611f5c977225881c82d6560297e389cd6ca99d365b31d8"},
		{"podman outbound", engine.KindPodman, wcat.NetworkOutbound, nil, "65f398a85abcce9d14561880f207de945b56e70cdb314b7b054e78c4174ed27f"},
		{"docker outbound", engine.KindDocker, wcat.NetworkOutbound, nil, "47083aef0e679083731ebffc814c577dfa7837b47616ff0fde650b3206e2f20e"},
		{"docker none", engine.KindDocker, wcat.NetworkNone, nil, "084bb32d898103dac661e52bfae6c7e3512eb7a2434e36854b7e8fd21fb160b4"},
	} {
		c := &InstalledState{
			ClientID: "woodhouse-example", WoodhouseClientID: "woodhouse-example",
			Image:      "example.com/woodhouse/woodhouse-example@" + digest('b'),
			Manifest:   testManifest("woodhouse-example", test.network, ">=2.0 <3"),
			ConfigJSON: `{"count":2}`, DevicePaths: test.devices, DesiredRunning: true,
		}
		req, err := m.buildCreate(c, engine.Info{Kind: test.kind})
		if err != nil {
			t.Fatal(err)
		}
		if got := req.Labels[labelConfigHash]; got != test.want {
			t.Errorf("%s: config hash = %s, want %s", test.name, got, test.want)
		}
	}
}
