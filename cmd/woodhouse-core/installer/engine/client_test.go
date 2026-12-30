package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// fakeEngine serves h on a unix socket in a temp dir and returns the path.
func fakeEngine(t *testing.T, h http.Handler) string {
	t.Helper()
	// Unix socket paths are short on some systems, so use a short dir.
	dir, err := os.MkdirTemp("", "eng")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "e.sock")
	lis, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.Listener = lis
	srv.Start()
	t.Cleanup(srv.Close)
	return path
}

func jsonReply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func detectHandler(version, info any) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/_ping", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "OK") })
	mux.HandleFunc("/version", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, version) })
	mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, info) })
	return mux
}

func TestDetect(t *testing.T) {
	tests := []struct {
		name    string
		version map[string]any
		info    map[string]any
		want    Info
	}{
		{
			"rootless podman",
			map[string]any{"Version": "5.4.0", "Arch": "arm64", "Components": []map[string]any{{"Name": "Podman Engine"}}},
			map[string]any{"SecurityOptions": []string{"name=seccomp,profile=default", "name=rootless"}},
			Info{Kind: KindPodman, Version: "5.4.0", Arch: "arm64", Rootless: true},
		},
		{
			"rootful docker",
			map[string]any{"Version": "29.0.1", "Arch": "x86_64", "Components": []map[string]any{{"Name": "Engine"}}},
			map[string]any{"SecurityOptions": []string{"name=seccomp,profile=builtin"}},
			Info{Kind: KindDocker, Version: "29.0.1", Arch: "amd64", Rootless: false},
		},
		{
			"rootless docker",
			map[string]any{"Version": "28.1.0", "Arch": "aarch64"},
			map[string]any{"SecurityOptions": []string{"name=seccomp,profile=builtin", "name=rootless", "name=cgroupns"}},
			Info{Kind: KindDocker, Version: "28.1.0", Arch: "arm64", Rootless: true},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := fakeEngine(t, detectHandler(test.version, test.info))
			_, got, err := Detect(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			test.want.SocketPath = path
			if got != test.want {
				t.Errorf("Info = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestDetectNoSocket(t *testing.T) {
	_, _, err := Detect(context.Background(), filepath.Join(t.TempDir(), "none.sock"))
	if err == nil {
		t.Fatal("Detect succeeded with no socket")
	}
}

func TestPullStream(t *testing.T) {
	var gotQuery string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Path + "?" + r.URL.RawQuery
		if strings.Contains(r.URL.Query().Get("fromImage"), "bad") {
			io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"errorDetail":{"message":"manifest unknown"},"error":"manifest unknown"}`+"\n")
			return
		}
		io.WriteString(w, `{"status":"Pulling"}`+"\n"+`{"status":"Pull complete","id":"abc"}`+"\n")
	})
	c := NewClient(fakeEngine(t, h))

	if err := c.PullImage(context.Background(), "example.com/x/y@sha256:aa", nil); err != nil {
		t.Fatalf("good pull: %s", err)
	}
	if want := "/images/create?fromImage=example.com%2Fx%2Fy%40sha256%3Aaa"; gotQuery != want {
		t.Errorf("request = %q, want %q", gotQuery, want)
	}
	err := c.PullImage(context.Background(), "example.com/bad@sha256:aa", nil)
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Errorf("bad pull error = %v", err)
	}
}

func TestPullProgress(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"status":"Pulling from x/y","id":"latest"}`+"\n"+
			`{"status":"Pulling fs layer","progressDetail":{},"id":"aaaaaaaaaaaa"}`+"\n"+
			`{"status":"Downloading","progressDetail":{"current":512,"total":2048},"progress":"[=>  ]","id":"aaaaaaaaaaaa"}`+"\n"+
			`{"status":"Pull complete","progressDetail":{},"id":"aaaaaaaaaaaa"}`+"\n"+
			`{"status":"Status: Downloaded newer image for x/y"}`+"\n")
	})
	c := NewClient(fakeEngine(t, h))
	var got []PullEvent
	if err := c.PullImage(context.Background(), "example.com/x/y@sha256:aa", func(ev PullEvent) { got = append(got, ev) }); err != nil {
		t.Fatal(err)
	}
	want := []PullEvent{
		{ID: "latest", Status: "Pulling from x/y"},
		{ID: "aaaaaaaaaaaa", Status: "Pulling fs layer"},
		{ID: "aaaaaaaaaaaa", Status: "Downloading", Current: 512, Total: 2048},
		{ID: "aaaaaaaaaaaa", Status: "Pull complete"},
		{Status: "Status: Downloaded newer image for x/y"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("events = %+v, want %+v", got, want)
	}
}

func TestStatusHandling(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/start") && strings.Contains(r.URL.Path, "running"):
			w.WriteHeader(http.StatusNotModified)
		case strings.HasSuffix(r.URL.Path, "/stop") && strings.Contains(r.URL.Path, "stopped"):
			w.WriteHeader(http.StatusNotModified)
		case strings.Contains(r.URL.Path, "missing"):
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"no such container"}`)
		case strings.Contains(r.URL.Path, "boom"):
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"message":"boom"}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	c := NewClient(fakeEngine(t, h))
	ctx := context.Background()

	if err := c.StartContainer(ctx, "running"); err != nil {
		t.Errorf("start 304: %s", err)
	}
	if err := c.StopContainer(ctx, "stopped", 5); err != nil {
		t.Errorf("stop 304: %s", err)
	}
	if err := c.StartContainer(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("start 404 = %v, want ErrNotFound", err)
	}
	if _, err := c.InspectContainer(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("inspect 404 = %v, want ErrNotFound", err)
	}
	err := c.RemoveContainer(ctx, "boom")
	if err == nil || errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "boom") {
		t.Errorf("remove 500 = %v", err)
	}
	if err := c.RemoveContainer(ctx, "fine"); err != nil {
		t.Errorf("remove 204: %s", err)
	}
}

func TestInspectAndList(t *testing.T) {
	var listQuery string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			listQuery = r.URL.RawQuery
			jsonReply(w, []map[string]any{{"Id": "c1", "Names": []string{"/wh-a"}, "Image": "img", "State": "running", "Labels": map[string]string{"k": "v"}}})
		case "/containers/c1/json":
			jsonReply(w, map[string]any{
				"Id": "c1", "Name": "/wh-a", "RestartCount": 3,
				"State":  map[string]any{"Status": "exited", "ExitCode": 2, "StartedAt": "2024-01-02T03:04:05.5Z", "FinishedAt": "0001-01-01T00:00:00Z"},
				"Config": map[string]any{"Labels": map[string]string{"k": "v"}},
			})
		case "/volumes":
			jsonReply(w, map[string]any{"Volumes": []map[string]any{{"Name": "v1"}, {"Name": "v2"}}})
		default:
			w.WriteHeader(404)
		}
	})
	c := NewClient(fakeEngine(t, h))
	ctx := context.Background()

	list, err := c.ListContainers(ctx, []string{"a=b", "c"})
	if err != nil || len(list) != 1 || list[0].ID != "c1" || list[0].State != "running" || list[0].Labels["k"] != "v" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if !strings.Contains(listQuery, "all=1") || !strings.Contains(listQuery, "filters=") {
		t.Errorf("list query = %q", listQuery)
	}
	info, err := c.InspectContainer(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	want := ContainerInfo{ID: "c1", Name: "wh-a", Labels: map[string]string{"k": "v"}, Status: "exited", ExitCode: 2, StartedAtMs: 1704164645500, RestartCount: 3}
	if !reflect.DeepEqual(info, want) {
		t.Errorf("info = %+v, want %+v", info, want)
	}
	vols, err := c.ListVolumes(ctx, []string{"a"})
	if err != nil || !reflect.DeepEqual(vols, []string{"v1", "v2"}) {
		t.Errorf("volumes = %v, %v", vols, err)
	}
}

func frame(stream byte, payload string) []byte {
	b := make([]byte, 8, 8+len(payload))
	b[0] = stream
	binary.BigEndian.PutUint32(b[4:], uint32(len(payload)))
	return append(b, payload...)
}

func TestDemuxLogs(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(frame(1, "hello\nwor"))
	stream.Write(frame(2, "oops\r\n"))
	stream.Write(frame(1, "ld\nlast"))
	var got []LogLine
	err := DemuxLogs(&stream, false, func(l LogLine) error { got = append(got, l); return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []LogLine{{Line: "hello"}, {Stderr: true, Line: "oops"}, {Line: "world"}, {Line: "last"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDemuxLogsTimestamps(t *testing.T) {
	var stream bytes.Buffer
	stream.Write(frame(1, "2024-01-02T03:04:05.123456789Z first line\n"))
	stream.Write(frame(2, "not-a-time text\n"))
	var got []LogLine
	if err := DemuxLogs(&stream, true, func(l LogLine) error { got = append(got, l); return nil }); err != nil {
		t.Fatal(err)
	}
	want := []LogLine{{TimeMs: 1704164645123, Line: "first line"}, {Stderr: true, Line: "not-a-time text"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestDemuxLogsTruncated(t *testing.T) {
	data := frame(1, "complete\n")
	data = append(data, frame(1, "cut off")[:12]...) // header plus part of the payload
	var got []string
	if err := DemuxLogs(bytes.NewReader(data), false, func(l LogLine) error { got = append(got, l.Line); return nil }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, []string{"complete"}) {
		t.Errorf("got %v", got)
	}
}

func TestLogsOverSocket(t *testing.T) {
	var query string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Write(frame(1, "2024-01-02T03:04:05Z hi\n"))
	})
	c := NewClient(fakeEngine(t, h))
	var got []LogLine
	err := c.Logs(context.Background(), "c1", LogOptions{Tail: 7, Follow: true, Timestamps: true}, func(l LogLine) error {
		got = append(got, l)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Line != "hi" || got[0].TimeMs != 1704164645000 {
		t.Errorf("got %+v", got)
	}
	for _, want := range []string{"tail=7", "follow=1", "timestamps=1", "stdout=1", "stderr=1"} {
		if !strings.Contains(query, want) {
			t.Errorf("query %q lacks %s", query, want)
		}
	}
}

func TestParseTimeMs(t *testing.T) {
	for in, want := range map[string]int64{
		"": 0, "0001-01-01T00:00:00Z": 0, "garbage": 0,
		"2024-01-02T03:04:05.5Z": 1704164645500,
	} {
		if got := ParseTimeMs(in); got != want {
			t.Errorf("ParseTimeMs(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestArchiveAndVolumeSize(t *testing.T) {
	var putBody []byte
	var putPath, putType string
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/abc/archive", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			if r.URL.Query().Get("path") != "/data" {
				http.Error(w, `{"message":"bad path"}`, http.StatusBadRequest)
				return
			}
			io.WriteString(w, "TARBYTES")
		case http.MethodPut:
			putPath, putType = r.URL.Query().Get("path"), r.Header.Get("Content-Type")
			putBody, _ = io.ReadAll(r.Body)
		}
	})
	mux.HandleFunc("/containers/gone/archive", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
	})
	mux.HandleFunc("/system/df", func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{"Volumes": []map[string]any{
			{"Name": "v1", "UsageData": map[string]any{"Size": 1234, "RefCount": 1}},
			{"Name": "v2", "UsageData": map[string]any{"Size": -1, "RefCount": 0}},
			{"Name": "v3"},
		}})
	})
	c := NewClient(fakeEngine(t, mux))
	ctx := context.Background()

	rc, err := c.CopyFrom(ctx, "abc", "/data")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != "TARBYTES" {
		t.Errorf("CopyFrom = %q", got)
	}
	if _, err := c.CopyFrom(ctx, "gone", "/data"); !errors.Is(err, ErrNotFound) {
		t.Errorf("CopyFrom of a missing container = %v, want ErrNotFound", err)
	}

	if err := c.CopyTo(ctx, "abc", "/", strings.NewReader("UPLOAD")); err != nil {
		t.Fatal(err)
	}
	if string(putBody) != "UPLOAD" || putPath != "/" || putType != "application/x-tar" {
		t.Errorf("CopyTo sent %q to %q as %q", putBody, putPath, putType)
	}

	if size, ok, err := c.VolumeSize(ctx, "v1"); err != nil || !ok || size != 1234 {
		t.Errorf("VolumeSize(v1) = %d, %v, %v", size, ok, err)
	}
	for _, name := range []string{"v2", "v3", "other"} {
		if _, ok, err := c.VolumeSize(ctx, name); err != nil || ok {
			t.Errorf("VolumeSize(%s) = ok %v, err %v; want unknown", name, ok, err)
		}
	}
}

func TestNetworks(t *testing.T) {
	var created map[string]any
	var removed, filters string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /networks/create", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&created)
		w.WriteHeader(http.StatusCreated)
		jsonReply(w, map[string]string{"Id": "n1"})
	})
	mux.HandleFunc("DELETE /networks/{name}", func(w http.ResponseWriter, r *http.Request) {
		removed = r.PathValue("name")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /networks", func(w http.ResponseWriter, r *http.Request) {
		filters = r.URL.Query().Get("filters")
		jsonReply(w, []map[string]string{{"Name": "example"}})
	})
	c := NewClient(fakeEngine(t, mux))
	ctx := context.Background()

	if err := c.CreateNetwork(ctx, "example", map[string]string{"a": "b"}, true); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"Name": "example", "Driver": "bridge", "Internal": true, "Labels": map[string]any{"a": "b"}}
	if !reflect.DeepEqual(created, want) {
		t.Errorf("create body = %v", created)
	}
	names, err := c.ListNetworks(ctx, []string{"a=b"})
	if err != nil || !reflect.DeepEqual(names, []string{"example"}) || filters != `{"label":["a=b"]}` {
		t.Errorf("list = %v, %v, filters %s", names, err, filters)
	}
	if err := c.RemoveNetwork(ctx, "example"); err != nil || removed != "example" {
		t.Errorf("remove = %v, %q", err, removed)
	}

	b, err := json.Marshal(CreateRequest{NetworkingConfig: &NetworkingConfig{EndpointsConfig: map[string]EndpointSettings{
		"podman": {}, "example": {Aliases: []string{"alias"}},
	}}})
	if err != nil || !strings.Contains(string(b), `"NetworkingConfig":{"EndpointsConfig":{"example":{"Aliases":["alias"]},"podman":{}}}`) {
		t.Errorf("request = %s, %v", b, err)
	}
}
