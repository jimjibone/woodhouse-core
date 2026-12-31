package installer

import (
	"strings"
	"time"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer/engine"
	wcat "github.com/woodhouseio/woodhouse-sign/catalogue"
)

// pullStallTimeout is how long a pull may go without any progress before it
// is cancelled and failed.
const pullStallTimeout = 5 * time.Minute

const (
	// rateWindow is how far back the download rate looks. Docker reports in
	// 1 MiB steps, so on a slow link the window must span several.
	rateWindow = 30 * time.Second
	// rateMinSpan is the least history the rate needs before an ETA is given.
	rateMinSpan = 2 * time.Second
	// rateMinBytes is the least download in the window (or 1% of the total,
	// if less) before a rate is given.
	rateMinBytes = 64 << 10
	// minLayerIDLen is the shortest layer id that is matched to a digest.
	minLayerIDLen = 12
)

// pull is an image pull in flight.
type pull struct {
	// waiting are the containers waiting for the image.
	waiting map[waiter]bool
	cancel  func()
	stall   *time.Timer
	// stalled is set when the stall timer cancelled the pull.
	stalled bool
	prog    pullProgress
}

// waiter is a container waiting for a pull: a client's, or with companion
// set, one of its companions'.
type waiter struct{ client, companion string }

// layerProgress is the bytes of one layer.
type layerProgress struct {
	done  int64
	total int64
}

// pullProgress totals the bytes of a pull from its engine events.
type pullProgress struct {
	// layers are the known layers by hex digest. Empty if the catalogue
	// gave none, then layers are found in the events.
	layers map[string]*layerProgress
	// order is the layers' digests, for prefix matching.
	order []string
	// seen are the layers found in events, if none are known.
	seen map[string]*layerProgress
	// last is the latest event per layer id, to tell new events from
	// repeats.
	last map[string]engine.PullEvent

	// samples are the bytes done over time, oldest first, for the rate.
	samples []rateSample
}

type rateSample struct {
	at   time.Time
	done int64
}

func newPullProgress(layers []wcat.ImageLayer) pullProgress {
	p := pullProgress{seen: map[string]*layerProgress{}, last: map[string]engine.PullEvent{}}
	if len(layers) > 0 {
		p.layers = map[string]*layerProgress{}
		for _, l := range layers {
			hex := strings.TrimPrefix(l.Digest, "sha256:")
			if _, dup := p.layers[hex]; dup {
				continue
			}
			p.layers[hex] = &layerProgress{total: l.Size}
			p.order = append(p.order, hex)
		}
	}
	return p
}

// match finds the known layer an event id names: a prefix of the layer's hex
// digest, at least minLayerIDLen long, with or without "sha256:".
func (p *pullProgress) match(id string) *layerProgress {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) < minLayerIDLen {
		return nil
	}
	for _, hex := range p.order {
		if strings.HasPrefix(hex, id) {
			return p.layers[hex]
		}
	}
	return nil
}

// complete reports whether a status says the layer's download is over.
func complete(status string) bool {
	switch status {
	case "Download complete", "Verifying Checksum", "Extracting", "Pull complete", "Already exists":
		return true
	}
	return false
}

// add applies an event. It reports whether the pull made progress: any event
// that differs from the layer's last one.
func (p *pullProgress) add(ev engine.PullEvent, now time.Time) (progressed bool) {
	if prev, ok := p.last[ev.ID]; !ok || prev != ev {
		progressed = true
	}
	p.last[ev.ID] = ev

	var l *layerProgress
	if p.layers != nil {
		l = p.match(ev.ID)
	} else if ev.ID != "" {
		if l = p.seen[ev.ID]; l == nil {
			l = &layerProgress{}
			p.seen[ev.ID] = l
		}
	}
	if l != nil {
		switch {
		case ev.Status == "Downloading":
			if p.layers == nil && ev.Total > l.total {
				l.total = ev.Total
			}
			l.done = max(l.done, ev.Current)
		case complete(ev.Status):
			l.done = l.total
		}
		if l.done > l.total {
			l.done = l.total
		}
	}
	p.sample(now)
	return progressed
}

// sample records the bytes done now, keeping one sample older than the
// window as its start.
func (p *pullProgress) sample(now time.Time) {
	done, _ := p.bytes()
	p.samples = append(p.samples, rateSample{at: now, done: done})
	for len(p.samples) > 2 && now.Sub(p.samples[1].at) >= rateWindow {
		p.samples = p.samples[1:]
	}
}

// rate is the download rate in bytes per second over the window up to now,
// and false if there is too little history. Time since the last event counts,
// so the rate falls while nothing arrives.
func (p *pullProgress) rate(now time.Time) (float64, bool) {
	if len(p.samples) == 0 {
		return 0, false
	}
	first := p.samples[0]
	for _, s := range p.samples {
		if now.Sub(s.at) <= rateWindow {
			break
		}
		first = s
	}
	span := now.Sub(first.at)
	if span < rateMinSpan {
		return 0, false
	}
	// A few bytes (a tiny layer finishing) say nothing about the rate.
	done, total := p.bytes()
	if done-first.done < min(rateMinBytes, total/100) {
		return 0, false
	}
	return float64(done-first.done) / span.Seconds(), true
}

// bytes returns the bytes done and the total so far.
func (p *pullProgress) bytes() (done, total int64) {
	layers := p.layers
	if layers == nil {
		layers = p.seen
	}
	for _, l := range layers {
		done += l.done
		total += l.total
	}
	return done, total
}

// eta returns the time left at now, or zero if the total is not known or
// the rate is not.
func (p *pullProgress) eta(now time.Time) time.Duration {
	done, total := p.bytes()
	rate, ok := p.rate(now)
	if p.layers == nil || !ok || rate <= 0 || done >= total {
		return 0
	}
	return time.Duration(float64(total-done) / rate * float64(time.Second))
}

// pullProgress is the progress of the pull a container is waiting for. Before
// the pull has events it is zero bytes done, of the catalogue's total if
// that is known, which it only is for a client's own image.
func (m *Manager) pullProgress(w waiter) *clientsapi.PullProgress {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.pulls {
		if !p.waiting[w] {
			continue
		}
		done, total := p.prog.bytes()
		return &clientsapi.PullProgress{
			BytesDone:  done,
			BytesTotal: total,
			TotalKnown: p.prog.layers != nil,
			EtaMs:      p.prog.eta(m.now()).Milliseconds(),
		}
	}
	out := &clientsapi.PullProgress{}
	if c, ok := m.state.Clients[w.client]; ok && w.companion == "" && len(c.Layers) > 0 {
		for _, l := range c.Layers {
			out.BytesTotal += l.Size
		}
		out.TotalKnown = true
	}
	return out
}
