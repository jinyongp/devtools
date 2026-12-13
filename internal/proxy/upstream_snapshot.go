package proxy

import (
	"cmp"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/tasks"
)

// The proxy daemon keeps bounded counts of upstream failures and publishes them
// to one private file, so they can be read after the daemon is gone.
const (
	upstreamSnapshotFile  = "upstream.json"
	upstreamSchemaVersion = 1
	upstreamMaxKeys       = 256
	upstreamMaxEpisodes   = 32
	upstreamMaxBytes      = 64 << 10
	upstreamEpisodeGap    = 2 * time.Second
	upstreamWriteInterval = 5 * time.Second
)

// Pool kinds name the backend connection pool that saw the request.
const (
	UpstreamPoolListener = "listener"
	UpstreamPoolExposure = "exposure"
	UpstreamPoolLegacy   = "legacy"
)

// UpstreamEpisode is a run of events no more than two seconds apart.
type UpstreamEpisode struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Count uint64    `json:"count"`
}

// UpstreamKey is what events are grouped by.
type UpstreamKey struct {
	Pool       string `json:"pool"`
	ListenerID string `json:"listener_id,omitempty"`
	ExposureID string `json:"exposure_id,omitempty"`
	Route      string `json:"route"`
	Port       int    `json:"port"`
	Category   string `json:"category"`
	Phase      string `json:"phase,omitempty"`
	Status     int    `json:"status,omitempty"`
}

// UpstreamEntry aggregates the events that share a pool, route, backend port,
// category, phase, and backend status.
type UpstreamEntry struct {
	UpstreamKey
	Count     uint64    `json:"count"`
	FirstSeen time.Time `json:"first_seen"`
	LastSeen  time.Time `json:"last_seen"`
	// LastElapsed is a coarse duration bucket and LastMethod is "safe" or
	// "unsafe", both for the latest event.
	LastElapsed string `json:"last_elapsed"`
	LastMethod  string `json:"last_method"`
	// LastAttempts and LastWait are set when the latest event needed more than
	// one dial.
	LastAttempts int               `json:"last_attempts,omitempty"`
	LastWait     string            `json:"last_wait,omitempty"`
	LastFamily   string            `json:"last_family,omitempty"`
	Episodes     []UpstreamEpisode `json:"episodes"`
}

// Failure reports whether the proxy itself failed the request. Canceled
// requests, backend 5xx responses and connections that succeeded on a later
// dial or over ::1 are counted but are not proxy failures.
func (e UpstreamEntry) Failure() bool {
	switch e.Category {
	case UpstreamClientCanceled, UpstreamBackendStatus, UpstreamConnectRetried, UpstreamIPv6OnlyBackend:
		return false
	}
	return true
}

// UpstreamSnapshot holds what the latest daemon observed since it started.
// Entries are ordered from the most recently seen.
type UpstreamSnapshot struct {
	SchemaVersion int       `json:"schema_version"`
	StartedAt     time.Time `json:"started_at"`
	WrittenAt     time.Time `json:"written_at"`
	// Dropped counts events the entries leave out because of the size limits.
	Dropped uint64          `json:"dropped"`
	Entries []UpstreamEntry `json:"entries"`
}

// UpstreamDiagnostics reads the published snapshot. available is false when it
// is missing, unreadable, or of an unknown version, which says nothing about
// whether requests failed.
func (m Manager) UpstreamDiagnostics() (snapshot UpstreamSnapshot, available bool) {
	if err := tasks.ReadPrivate(m.path(upstreamSnapshotFile), &snapshot); err != nil || snapshot.SchemaVersion != upstreamSchemaVersion {
		return UpstreamSnapshot{}, false
	}
	return snapshot, true
}

// upstreamRecorder aggregates in memory and writes at most once per interval,
// never on the request path.
type upstreamRecorder struct {
	write    func(UpstreamSnapshot) error
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	entries map[UpstreamKey]*UpstreamEntry
	started time.Time
	written time.Time
	dropped uint64
	dirty   bool
	running bool
	closed  bool
	timer   *time.Timer

	writeMu sync.Mutex
}

func (m Manager) upstreamRecorder() *upstreamRecorder {
	return newUpstreamRecorder(func(snapshot UpstreamSnapshot) error {
		return m.write(upstreamSnapshotFile, snapshot)
	}, upstreamWriteInterval)
}

func newUpstreamRecorder(write func(UpstreamSnapshot) error, interval time.Duration) *upstreamRecorder {
	r := &upstreamRecorder{write: write, interval: interval, now: time.Now, entries: map[UpstreamKey]*UpstreamEntry{}}
	r.started = r.timestamp()
	return r
}

func (r *upstreamRecorder) timestamp() time.Time { return r.now().UTC().Truncate(time.Millisecond) }

// start publishes an empty snapshot, replacing the previous daemon's, so that
// having no failures can be told apart from having no diagnostics.
func (r *upstreamRecorder) start() {
	r.mu.Lock()
	r.running, r.dirty = true, true
	r.mu.Unlock()
	r.flush()
}

// close writes what is still unpublished. Later events are ignored.
func (r *upstreamRecorder) close() {
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()
	r.flush()
}

// observer records events for one backend connection pool.
func (r *upstreamRecorder) observer(pool, listenerID, exposureID string) func(upstreamEvent) {
	if r == nil {
		return nil
	}
	return func(event upstreamEvent) {
		r.record(UpstreamKey{Pool: pool, ListenerID: listenerID, ExposureID: exposureID, Route: event.Route, Port: event.Port, Category: event.Category, Phase: event.Phase, Status: event.Status}, event)
	}
}

func (r *upstreamRecorder) record(key UpstreamKey, event upstreamEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	now := r.timestamp()
	entry := r.entries[key]
	if entry == nil {
		if len(r.entries) >= upstreamMaxKeys {
			r.dropped++
			r.dirty = true
			r.schedule()
			return
		}
		entry = &UpstreamEntry{UpstreamKey: key, FirstSeen: now}
		r.entries[key] = entry
	}
	entry.Count++
	entry.LastSeen = now
	entry.LastElapsed = elapsedBucket(event.Elapsed)
	entry.LastFamily = event.Family
	entry.LastAttempts, entry.LastWait = 0, ""
	if event.Attempts > 1 {
		entry.LastAttempts, entry.LastWait = event.Attempts, elapsedBucket(event.Waited)
	}
	entry.LastMethod = "unsafe"
	if event.Safe {
		entry.LastMethod = "safe"
	}
	if last := len(entry.Episodes) - 1; last >= 0 && now.Sub(entry.Episodes[last].End) <= upstreamEpisodeGap {
		entry.Episodes[last].End = now
		entry.Episodes[last].Count++
	} else {
		entry.Episodes = append(entry.Episodes, UpstreamEpisode{Start: now, End: now, Count: 1})
		if len(entry.Episodes) > upstreamMaxEpisodes {
			entry.Episodes = entry.Episodes[1:]
		}
	}
	r.dirty = true
	r.schedule()
}

func elapsedBucket(elapsed time.Duration) string {
	switch {
	case elapsed < 10*time.Millisecond:
		return "<10ms"
	case elapsed < 100*time.Millisecond:
		return "<100ms"
	case elapsed < time.Second:
		return "<1s"
	case elapsed < 5*time.Second:
		return "<5s"
	}
	return ">=5s"
}

// schedule arms the next write. The caller holds mu.
func (r *upstreamRecorder) schedule() {
	if !r.running || r.closed || !r.dirty || r.timer != nil {
		return
	}
	r.timer = time.AfterFunc(max(0, r.written.Add(r.interval).Sub(r.now())), r.flush)
}

func (r *upstreamRecorder) flush() {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	r.mu.Lock()
	r.timer = nil
	if !r.running || !r.dirty {
		r.mu.Unlock()
		return
	}
	r.dirty = false
	r.written = r.now()
	snapshot := r.snapshot()
	r.mu.Unlock()
	fitSnapshot(&snapshot)
	err := r.write(snapshot)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.dirty = true
	}
	r.schedule()
}

// snapshot copies the current state. The caller holds mu.
func (r *upstreamRecorder) snapshot() UpstreamSnapshot {
	snapshot := UpstreamSnapshot{SchemaVersion: upstreamSchemaVersion, StartedAt: r.started, WrittenAt: r.timestamp(), Dropped: r.dropped, Entries: make([]UpstreamEntry, 0, len(r.entries))}
	for _, entry := range r.entries {
		value := *entry
		value.Episodes = slices.Clone(entry.Episodes)
		snapshot.Entries = append(snapshot.Entries, value)
	}
	slices.SortFunc(snapshot.Entries, func(a, b UpstreamEntry) int {
		return cmp.Or(b.LastSeen.Compare(a.LastSeen), cmp.Compare(a.Route, b.Route), cmp.Compare(a.Category, b.Category))
	})
	return snapshot
}

// fitSnapshot keeps the file within its size limit, giving up old episodes
// before the least recently seen entries.
func fitSnapshot(snapshot *UpstreamSnapshot) {
	for episodes := upstreamMaxEpisodes; ; {
		body, err := json.Marshal(snapshot)
		if err != nil || len(body) <= upstreamMaxBytes || len(snapshot.Entries) == 0 {
			return
		}
		if episodes > 0 {
			episodes /= 2
			for i := range snapshot.Entries {
				kept := snapshot.Entries[i].Episodes
				snapshot.Entries[i].Episodes = kept[max(0, len(kept)-episodes):]
			}
			continue
		}
		keep := len(snapshot.Entries) * 3 / 4
		for _, omitted := range snapshot.Entries[keep:] {
			snapshot.Dropped += omitted.Count
		}
		snapshot.Entries = snapshot.Entries[:keep]
	}
}
