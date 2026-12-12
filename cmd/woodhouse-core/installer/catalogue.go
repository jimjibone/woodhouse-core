package installer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jimjibone/log"
	"github.com/jimjibone/woodhouse-core/shared/atomicfile"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
	"github.com/woodhouseio/woodhouse-sign/sign"
)

const (
	fetchTimeout = 30 * time.Second
	maxFetchSize = 4 << 20
)

// Catalogue fetches, verifies and caches one channel's signed index.
type Catalogue struct {
	url     string // With the channel filled in.
	channel string
	keys    []*sign.PublicKey
	dir     string // Cache directory.
	http    *http.Client
	now     func() time.Time

	// minSerial returns the highest serial ever accepted; record stores a
	// newly accepted one.
	minSerial func() uint64
	record    func(serial uint64)

	refreshMu sync.Mutex // Serialises refreshes.

	mu        sync.Mutex
	index     *wcat.Index
	fetchedAt time.Time
	lastErr   string
}

// CatalogueOptions configure a Catalogue.
type CatalogueOptions struct {
	URL       string // May contain {channel}.
	Channel   string
	Keys      []*sign.PublicKey
	CacheDir  string
	HTTP      *http.Client // Nil means a client with a 30s timeout.
	Now       func() time.Time
	MinSerial func() uint64
	Record    func(serial uint64)
}

func NewCatalogue(opts CatalogueOptions) *Catalogue {
	c := &Catalogue{
		url:       strings.ReplaceAll(opts.URL, "{channel}", opts.Channel),
		channel:   opts.Channel,
		keys:      opts.Keys,
		dir:       opts.CacheDir,
		http:      opts.HTTP,
		now:       opts.Now,
		minSerial: opts.MinSerial,
		record:    opts.Record,
	}
	if c.http == nil {
		c.http = &http.Client{Timeout: fetchTimeout}
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.minSerial == nil {
		c.minSerial = func() uint64 { return 0 }
	}
	if c.record == nil {
		c.record = func(uint64) {}
	}
	return c
}

// Snapshot is the catalogue as last accepted.
type Snapshot struct {
	Index     *wcat.Index // Nil if nothing was ever accepted.
	Expired   bool
	FetchedAt time.Time
	LastError string
}

// Snapshot returns the accepted index, which may come from the cache. An
// expired index is still returned, with the expiry in LastError.
func (c *Catalogue) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Snapshot{Index: c.index, FetchedAt: c.fetchedAt, LastError: c.lastErr}
	if c.index != nil && c.now().After(c.index.Expires) {
		s.Expired = true
		msg := "catalogue expired " + c.index.Expires.Format(time.RFC3339)
		if s.LastError != "" {
			msg += "; " + s.LastError
		}
		s.LastError = msg
	}
	return s
}

func (c *Catalogue) cachePaths() (body, sig string) {
	base := filepath.Join(c.dir, c.channel+".json")
	return base, base + ".sig"
}

// LoadCache loads and re-verifies the cached index, if there is one. The
// cache may be expired: it is kept for listing, and Snapshot reports it.
func (c *Catalogue) LoadCache() {
	bodyPath, sigPath := c.cachePaths()
	body, err := os.ReadFile(bodyPath)
	if err != nil {
		if !os.IsNotExist(err) {
			c.setErr(fmt.Errorf("read cached catalogue: %w", err))
		}
		return
	}
	sig, err := os.ReadFile(sigPath)
	if err != nil {
		c.setErr(fmt.Errorf("read cached catalogue signature: %w", err))
		return
	}
	// Verify as of the epoch so an expired cache still loads; Snapshot
	// reports the expiry.
	idx, err := wcat.VerifyIndex(c.keys, body, sig, c.channel, time.Unix(0, 0), 0)
	if err != nil {
		c.setErr(fmt.Errorf("cached catalogue: %w", err))
		return
	}
	c.record(idx.Serial)
	c.mu.Lock()
	c.index = idx
	c.mu.Unlock()
}

func (c *Catalogue) setErr(err error) {
	c.mu.Lock()
	c.lastErr = err.Error()
	c.mu.Unlock()
}

// Refresh fetches the index and signature and accepts them if they verify.
// An older serial than one already accepted is a stale CDN copy: it changes
// nothing and is not an error. Other failures set the last error and keep
// the cached index.
func (c *Catalogue) Refresh(ctx context.Context) error {
	c.refreshMu.Lock()
	defer c.refreshMu.Unlock()

	err := c.refresh(ctx)
	switch {
	case err == nil:
		c.mu.Lock()
		c.lastErr = ""
		c.mu.Unlock()
	case errors.Is(err, wcat.ErrRollback):
		log.Debugf("installer: catalogue fetch returned an older serial, keeping the current one: %s", err)
		c.mu.Lock()
		c.lastErr = ""
		c.fetchedAt = c.now()
		c.mu.Unlock()
		return nil
	default:
		c.setErr(err)
	}
	return err
}

func (c *Catalogue) refresh(ctx context.Context) error {
	body, err := c.fetch(ctx, c.url)
	if err != nil {
		return err
	}
	sig, err := c.fetch(ctx, c.url+".sig")
	if err != nil {
		return err
	}
	idx, err := wcat.VerifyIndex(c.keys, body, sig, c.channel, c.now(), c.minSerial())
	if err != nil {
		return err
	}
	if err := c.writeCache(body, sig); err != nil {
		// The index is good; only the cache is lost.
		log.Warnf("installer: failed to cache the catalogue: %s", err)
	}
	c.record(idx.Serial)
	c.mu.Lock()
	c.index = idx
	c.fetchedAt = c.now()
	c.mu.Unlock()
	return nil
}

func (c *Catalogue) fetch(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch catalogue: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch catalogue: %s returned %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchSize+1))
	if err != nil {
		return nil, fmt.Errorf("fetch catalogue: %w", err)
	}
	if len(body) > maxFetchSize {
		return nil, fmt.Errorf("fetch catalogue: %s is larger than %d bytes", url, maxFetchSize)
	}
	return body, nil
}

func (c *Catalogue) writeCache(body, sig []byte) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	bodyPath, sigPath := c.cachePaths()
	// The signature goes first: a body with a stale signature fails to
	// verify on load, while the reverse would too, so order only matters
	// for which half is old after a crash. Either way the cache is dropped.
	if err := atomicfile.WriteFile(sigPath, 0o600, bytes.NewReader(sig)); err != nil {
		return err
	}
	return atomicfile.WriteFile(bodyPath, 0o600, bytes.NewReader(body))
}
