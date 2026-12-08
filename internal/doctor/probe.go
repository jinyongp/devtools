package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jinyongp/devtools/internal/process"
	"github.com/jinyongp/devtools/internal/progress"
	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
)

type probeResult struct {
	reason, observed, detail string
	exitCode                 int
}

type cacheEntry struct {
	info   os.FileInfo
	key    [32]byte
	label  string
	result probeResult
}
type Cache struct {
	mu      sync.Mutex
	entries []cacheEntry
}
type cacheKey struct{}

func WithCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, cacheKey{}, &Cache{})
}

func probe(ctx context.Context, path, name string, tool project.Tool, dir string, environment []string) probeResult {
	info, _ := os.Stat(path)
	raw, _ := json.Marshal([]any{path, tool.VersionProbeKey(), dir, environment})
	key := sha256.Sum256(raw)
	label := strings.ToLower(name)
	cache, _ := ctx.Value(cacheKey{}).(*Cache)
	if cache != nil {
		cache.mu.Lock()
		for _, e := range cache.entries {
			if e.key == key && (e.label == "" || e.label == label) && info != nil && e.info != nil && os.SameFile(info, e.info) && info.Size() == e.info.Size() && info.ModTime() == e.info.ModTime() {
				cache.mu.Unlock()
				return e.result
			}
		}
		cache.mu.Unlock()
	}
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	defer progress.Begin(ctx, "Checking the version of "+name)()
	output := &limitedOutput{}
	code, e := process.Execute(bounded, append([]string{path}, tool.VersionArgs...), dir, environment, nil,
		probeStream{output, &output.stdout}, probeStream{output, &output.stderr})
	var result probeResult
	cacheLabel := ""
	switch {
	case ctx.Err() != nil:
		result.reason = "deadline_exceeded"
		if errors.Is(ctx.Err(), context.Canceled) {
			result.reason = "canceled"
		}
	case bounded.Err() != nil:
		result.reason = "timeout"
	case output.truncated:
		result.reason = "output_limit"
	case e != nil && e.Details["reason"] == protocol.ExecutableDependencyMissing:
		result.reason = protocol.ExecutableDependencyMissing
	case e != nil:
		result = probeResult{reason: "probe_failed", detail: "execution_error"}
	case code != 0:
		result = probeResult{reason: "probe_failed", detail: "nonzero_exit", exitCode: code}
	default:
		executable := versionExecutableName(path)
		read := func(names ...string) probeResult {
			if tool.VersionOutput == nil {
				return detectVersion(output.stdout.String(), output.stderr.String(), names...)
			}
			return selectVersion(output.stdout.String(), output.stderr.String(), *tool.VersionOutput, names...)
		}
		result = read(executable)
		if result.reason == "version_unreadable" && result.detail != "invalid_version_record" &&
			(tool.VersionOutput == nil || tool.VersionOutput.Pattern == "" && tool.VersionOutput.JSONPointer == "") {
			// A registered product name can identify a renamed executable. Only
			// results that did not need this fallback can be shared across names.
			cacheLabel = label
			if label != "" && label != executable {
				result = read(executable, label)
			}
		}
	}
	if after, err := os.Stat(path); ctx.Err() == nil && (err != nil || info == nil || !os.SameFile(info, after) || info.Size() != after.Size() || info.ModTime() != after.ModTime()) {
		result = probeResult{reason: "executable_changed"}
	}
	if cache != nil && ctx.Err() == nil {
		cache.mu.Lock()
		cache.entries = append(cache.entries, cacheEntry{info: info, key: key, label: cacheLabel, result: result})
		cache.mu.Unlock()
	}
	return result
}

const probeOutputLimit = 16 << 10

type limitedOutput struct {
	mu             sync.Mutex
	stdout, stderr strings.Builder
	truncated      bool
}

type probeStream struct {
	output *limitedOutput
	stream *strings.Builder
}

func (w probeStream) Write(p []byte) (int, error) {
	b := w.output
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	remaining := probeOutputLimit - b.stdout.Len() - b.stderr.Len()
	if len(p) > remaining {
		p = p[:remaining]
		b.truncated = true
	}
	_, _ = w.stream.Write(p)
	return n, nil
}
