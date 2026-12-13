package proxy

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/ports"
	"github.com/jinyongp/devtools/internal/protocol"
)

// UpstreamRecord is one snapshot entry with the route and listener it belongs
// to. Host, Proxy and Listener are null when the declaration no longer exists
// or cannot be read.
type UpstreamRecord struct {
	UpstreamEntry
	Host      *string `json:"host"`
	Proxy     *string `json:"proxy"`
	Listener  *string `json:"listener"`
	IsFailure bool    `json:"failure"`
}

// UpstreamReport answers what the proxy recorded. Items is null when the
// diagnostics are unavailable, which is different from an empty list.
type UpstreamReport struct {
	Available bool             `json:"available"`
	StartedAt *time.Time       `json:"started_at"`
	WrittenAt *time.Time       `json:"written_at"`
	Dropped   uint64           `json:"dropped"`
	Items     []UpstreamRecord `json:"items"`
	// OtherFailures counts failed requests on listeners outside the selection.
	OtherFailures uint64 `json:"other_listener_failures"`
}

// UpstreamErrors reports the recorded failures of the selected listener, or of
// every listener. Proxy failures come first, then the most recently seen.
func (m Manager) UpstreamErrors(ctx context.Context, name string, all bool) (UpstreamReport, *protocol.Error) {
	out := UpstreamReport{}
	if all && name != "" {
		return out, proxyFailure("invalid_argument")
	}
	state, e := m.portStore().Read()
	if e != nil {
		return out, e
	}
	selected := network.ListenerName(name)
	listeners := map[string]string{}
	found := false
	if state.Network != nil {
		for _, definition := range state.Network.Listeners {
			listeners[definition.ID] = definition.Name
			found = found || definition.Name == selected
		}
	}
	if name != "" && !found {
		return out, ports.MissingListener(name)
	}
	snapshot, available := m.UpstreamDiagnostics()
	if !available {
		return out, nil
	}
	out.Available, out.Dropped, out.Items = true, snapshot.Dropped, []UpstreamRecord{}
	out.StartedAt, out.WrittenAt = &snapshot.StartedAt, &snapshot.WrittenAt

	routes := map[string]Item{}
	if len(snapshot.Entries) > 0 {
		// Names are a convenience; the recorded route key stands without them.
		if items, e := m.resolver().List(ctx, ""); e == nil {
			for _, item := range items {
				routes[item.Ref().Key()] = item
			}
		}
	}
	for _, entry := range snapshot.Entries {
		record := UpstreamRecord{UpstreamEntry: entry, IsFailure: entry.Failure()}
		// The single legacy daemon serves the default listener.
		listener := network.ListenerName("")
		if entry.Pool != UpstreamPoolLegacy {
			listener = listeners[entry.ListenerID]
		}
		if listener != "" {
			record.Listener = &listener
		}
		if !all && listener != selected {
			if record.IsFailure {
				out.OtherFailures += entry.Count
			}
			continue
		}
		if item, ok := routes[entry.Route]; ok {
			record.Host, record.Proxy = item.Host, item.Proxy
		}
		out.Items = append(out.Items, record)
	}
	slices.SortStableFunc(out.Items, func(a, b UpstreamRecord) int {
		if a.IsFailure != b.IsFailure {
			if a.IsFailure {
				return -1
			}
			return 1
		}
		return cmp.Compare(b.LastSeen.UnixNano(), a.LastSeen.UnixNano())
	})
	return out, nil
}

// UpstreamAdvice describes a recorded category in the words of the error page.
func UpstreamAdvice(category string) (description, action string) {
	if category == UpstreamBackendStatus {
		return "The server itself returned an error status.", "Check the server logs."
	}
	page, ok := upstreamPages[category]
	if !ok {
		page = upstreamPages[UpstreamOther]
	}
	return page.Description, page.Action
}
