package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to a Docker-compatible engine over a unix socket.
type Client struct {
	socket string
	http   *http.Client
}

// NewClient returns a client for the engine listening on the unix socket at
// path. Nothing is dialled until the first call.
func NewClient(path string) *Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		DisableCompression: true,
	}
	// No overall timeout: pulls and followed logs are long. Callers use ctx.
	return &Client{socket: path, http: &http.Client{Transport: transport}}
}

// Detect connects to the engine at path and describes it.
func Detect(ctx context.Context, path string) (*Client, Info, error) {
	c := NewClient(path)
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.Ping(pingCtx); err != nil {
		return nil, Info{}, err
	}
	var version struct {
		Version    string
		Arch       string
		Components []struct{ Name string }
	}
	if err := c.getJSON(pingCtx, "/version", nil, &version); err != nil {
		return nil, Info{}, fmt.Errorf("version: %w", err)
	}
	var info struct{ SecurityOptions []string }
	if err := c.getJSON(pingCtx, "/info", nil, &info); err != nil {
		return nil, Info{}, fmt.Errorf("info: %w", err)
	}
	out := Info{Kind: KindDocker, Version: version.Version, Arch: NormaliseArch(version.Arch), SocketPath: path}
	for _, component := range version.Components {
		if strings.Contains(component.Name, "Podman") {
			out.Kind = KindPodman
		}
	}
	for _, opt := range info.SecurityOptions {
		for _, part := range strings.Split(opt, ",") {
			if strings.TrimSpace(part) == "name=rootless" {
				out.Rootless = true
			}
		}
	}
	return c, out, nil
}

// NormaliseArch maps uname style names to the names images use.
func NormaliseArch(arch string) string {
	switch arch {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return arch
}

// statusError is a non-2xx answer from the engine.
type statusError struct {
	code    int
	message string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("engine returned %d: %s", e.code, e.message)
}

func (e *statusError) Unwrap() error {
	if e.code == http.StatusNotFound {
		return ErrNotFound
	}
	return nil
}

// do sends a request. Statuses in ok are success; the caller closes the body.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, ok ...int) (*http.Response, error) {
	var reader io.Reader
	contentType := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
		contentType = "application/json"
	}
	return c.doBody(ctx, method, path, query, reader, contentType, ok...)
}

// doBody is do with a raw request body.
func (c *Client) doBody(ctx context.Context, method, path string, query url.Values, reader io.Reader, contentType string, ok ...int) (*http.Response, error) {
	u := url.URL{Scheme: "http", Host: "engine", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	for _, code := range ok {
		if resp.StatusCode == code {
			return resp, nil
		}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	message := strings.TrimSpace(string(raw))
	var parsed struct{ Message string }
	if json.Unmarshal(raw, &parsed) == nil && parsed.Message != "" {
		message = parsed.Message
	}
	return nil, &statusError{code: resp.StatusCode, message: message}
}

// call sends a request and decodes a JSON answer into out, if given.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any, ok ...int) error {
	resp, err := c.do(ctx, method, path, query, in, ok...)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func (c *Client) getJSON(ctx context.Context, path string, query url.Values, out any) error {
	return c.call(ctx, http.MethodGet, path, query, nil, out)
}

func (c *Client) Ping(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// PullImage pulls ref. The answer is a JSON progress stream with status 200
// even when the pull fails, so the stream is read to the end and any error
// message in it fails the pull. progress, if not nil, gets each event.
func (c *Client) PullImage(ctx context.Context, ref string, progress func(PullEvent)) error {
	resp, err := c.do(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {ref}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			ID             string
			Status         string
			ProgressDetail struct{ Current, Total int64 }
			Error          string
			ErrorDetail    struct{ Message string }
		}
		if err := dec.Decode(&msg); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		if msg.Error != "" || msg.ErrorDetail.Message != "" {
			text := msg.Error
			if text == "" {
				text = msg.ErrorDetail.Message
			}
			return fmt.Errorf("pull %s: %s", ref, text)
		}
		if progress != nil && (msg.ID != "" || msg.Status != "") {
			progress(PullEvent{ID: msg.ID, Status: msg.Status, Current: msg.ProgressDetail.Current, Total: msg.ProgressDetail.Total})
		}
	}
}

func (c *Client) InspectImage(ctx context.Context, ref string) (ImageInfo, error) {
	var out struct {
		ID           string `json:"Id"`
		RepoDigests  []string
		Architecture string
	}
	if err := c.getJSON(ctx, "/images/"+ref+"/json", nil, &out); err != nil {
		return ImageInfo{}, err
	}
	return ImageInfo{ID: out.ID, RepoDigests: out.RepoDigests, Architecture: NormaliseArch(out.Architecture)}, nil
}

func (c *Client) CreateContainer(ctx context.Context, name string, req CreateRequest) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := c.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, req, &out)
	return out.ID, err
}

// 304 means the container is already in the wanted state.
func (c *Client) StartContainer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil, http.StatusNotModified)
}

func (c *Client) StopContainer(ctx context.Context, id string, timeoutSeconds int) error {
	q := url.Values{"t": {strconv.Itoa(timeoutSeconds)}}
	return c.call(ctx, http.MethodPost, "/containers/"+id+"/stop", q, nil, nil, http.StatusNotModified)
}

func (c *Client) RestartContainer(ctx context.Context, id string, timeoutSeconds int) error {
	q := url.Values{"t": {strconv.Itoa(timeoutSeconds)}}
	return c.call(ctx, http.MethodPost, "/containers/"+id+"/restart", q, nil, nil)
}

func (c *Client) RemoveContainer(ctx context.Context, id string) error {
	return c.call(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}}, nil, nil)
}

func (c *Client) InspectContainer(ctx context.Context, id string) (ContainerInfo, error) {
	var out struct {
		ID           string `json:"Id"`
		Name         string
		RestartCount int
		State        struct {
			Status     string
			ExitCode   int
			StartedAt  string
			FinishedAt string
		}
		Config struct{ Labels map[string]string }
	}
	if err := c.getJSON(ctx, "/containers/"+id+"/json", nil, &out); err != nil {
		return ContainerInfo{}, err
	}
	return ContainerInfo{
		ID:           out.ID,
		Name:         strings.TrimPrefix(out.Name, "/"),
		Labels:       out.Config.Labels,
		Status:       out.State.Status,
		ExitCode:     out.State.ExitCode,
		StartedAtMs:  ParseTimeMs(out.State.StartedAt),
		FinishedAtMs: ParseTimeMs(out.State.FinishedAt),
		RestartCount: out.RestartCount,
	}, nil
}

// ParseTimeMs parses an engine timestamp to Unix milliseconds. Empty and
// zero ("0001-01-01...") times give 0.
func ParseTimeMs(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Year() <= 1 {
		return 0
	}
	return t.UnixMilli()
}

func labelFilters(labels []string) url.Values {
	filters, _ := json.Marshal(map[string][]string{"label": labels})
	return url.Values{"filters": {string(filters)}}
}

func (c *Client) ListContainers(ctx context.Context, labels []string) ([]ContainerSummary, error) {
	q := labelFilters(labels)
	q.Set("all", "1")
	var out []struct {
		ID     string `json:"Id"`
		Names  []string
		Image  string
		Labels map[string]string
		State  string
	}
	if err := c.getJSON(ctx, "/containers/json", q, &out); err != nil {
		return nil, err
	}
	list := make([]ContainerSummary, 0, len(out))
	for _, o := range out {
		list = append(list, ContainerSummary{ID: o.ID, Names: o.Names, Image: o.Image, Labels: o.Labels, State: o.State})
	}
	return list, nil
}

func (c *Client) Logs(ctx context.Context, id string, opts LogOptions, fn func(LogLine) error) error {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}}
	if opts.Tail > 0 {
		q.Set("tail", strconv.Itoa(opts.Tail))
	}
	if opts.Follow {
		q.Set("follow", "1")
	}
	if opts.Timestamps {
		q.Set("timestamps", "1")
	}
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = DemuxLogs(resp.Body, opts.Timestamps, fn)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (c *Client) CreateVolume(ctx context.Context, name string, labels map[string]string) error {
	body := map[string]any{"Name": name, "Labels": labels}
	return c.call(ctx, http.MethodPost, "/volumes/create", nil, body, nil)
}

func (c *Client) RemoveVolume(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, "/volumes/"+name, nil, nil, nil)
}

func (c *Client) ListVolumes(ctx context.Context, labels []string) ([]string, error) {
	var out struct{ Volumes []struct{ Name string } }
	if err := c.getJSON(ctx, "/volumes", labelFilters(labels), &out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out.Volumes))
	for _, v := range out.Volumes {
		names = append(names, v.Name)
	}
	return names, nil
}

// VolumeSize reads the volume's usage from the disk usage report, which
// Docker and podman both serve. A size below zero is "not computed".
func (c *Client) VolumeSize(ctx context.Context, name string) (int64, bool, error) {
	var out struct {
		Volumes []struct {
			Name      string
			UsageData *struct{ Size int64 }
		}
	}
	if err := c.getJSON(ctx, "/system/df", url.Values{"type": {"volume"}}, &out); err != nil {
		return 0, false, err
	}
	for _, v := range out.Volumes {
		if v.Name == name && v.UsageData != nil && v.UsageData.Size >= 0 {
			return v.UsageData.Size, true, nil
		}
	}
	return 0, false, nil
}

func (c *Client) CreateNetwork(ctx context.Context, name string, labels map[string]string, internal bool) error {
	body := map[string]any{"Name": name, "Driver": "bridge", "Internal": internal, "Labels": labels}
	return c.call(ctx, http.MethodPost, "/networks/create", nil, body, nil)
}

func (c *Client) RemoveNetwork(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, "/networks/"+name, nil, nil, nil)
}

func (c *Client) ListNetworks(ctx context.Context, labels []string) ([]string, error) {
	var out []struct{ Name string }
	if err := c.getJSON(ctx, "/networks", labelFilters(labels), &out); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(out))
	for _, n := range out {
		names = append(names, n.Name)
	}
	return names, nil
}

func (c *Client) CopyFrom(ctx context.Context, id, path string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodGet, "/containers/"+id+"/archive", url.Values{"path": {path}}, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (c *Client) CopyTo(ctx context.Context, id, path string, tar io.Reader) error {
	resp, err := c.doBody(ctx, http.MethodPut, "/containers/"+id+"/archive", url.Values{"path": {path}}, tar, "application/x-tar")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
