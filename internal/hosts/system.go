// Package hosts manages a bounded devtools-owned hosts block. Requests cannot
// select an arbitrary privileged write target.
package hosts

import (
	"bytes"

	"crypto/sha256"
	"encoding/hex"

	"net/netip"

	"sort"
	"strings"

	"github.com/jinyongp/devtools/internal/network"
	"github.com/jinyongp/devtools/internal/protocol"
)

const begin = "# BEGIN devtools managed hosts"
const end = "# END devtools managed hosts"
const maxHostsSize = 1 << 20

type Mapping struct {
	Host    string `json:"host"`
	Address string `json:"address"`
}
type Request struct {
	Expected       string    `json:"expected_digest"`
	Mappings       []Mapping `json:"mappings"`
	ReportProgress bool      `json:"report_progress,omitempty"`
}
type System struct{ Path string }

func failure(code string) *protocol.Error {
	exit := 3
	if code == "invalid_argument" {
		exit = 2
	}
	if code == "canceled" {
		return protocol.NewError(code, "The hosts operation was canceled.", 130, nil)
	}
	return protocol.NewError(code, "Hosts preparation could not safely apply the selected mappings.", exit, nil)
}
func storageFailure(cause error) *protocol.Error {
	return protocol.WithStorageDetails(protocol.NewError("io_error", "Cannot access private hosts storage.", 3, nil), "hosts", "access_storage", "hosts_store", cause)
}
func digest(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func split(b []byte) ([]byte, []byte, *protocol.Error) {
	start, finish := bytes.Index(b, []byte(begin)), bytes.Index(b, []byte(end))
	if start < 0 && finish < 0 {
		return b, nil, nil
	}
	if start < 0 || finish < start || bytes.Count(b, []byte(begin)) != 1 || bytes.Count(b, []byte(end)) != 1 || start > 0 && b[start-1] != '\n' {
		return nil, nil, failure("hosts_conflict")
	}
	last := finish + len(end)
	if last < len(b) && b[last] != '\n' && b[last] != '\r' {
		return nil, nil, failure("hosts_conflict")
	}
	if last < len(b) && b[last] == '\r' {
		last++
	}
	if last < len(b) && b[last] == '\n' {
		last++
	}
	outside := append(append([]byte{}, b[:start]...), b[last:]...)
	return outside, b[start:last], nil
}

func managedMappings(body []byte) (map[Mapping]bool, *protocol.Error) {
	_, block, e := split(body)
	if e != nil {
		return nil, e
	}
	entries := map[Mapping]bool{}
	for _, line := range strings.Split(string(block), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line == begin || line == end {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, failure("hosts_ownership_unknown")
		}
		entries[Mapping{Host: fields[1], Address: fields[0]}] = true
	}
	return entries, nil
}

// A marked block can belong to another user data root or an interrupted older
// installation. Its marker alone does not authorize replacing unknown mappings.
func validateOwnership(before []byte, known []Mapping) *protocol.Error {
	entries, e := managedMappings(before)
	if e != nil {
		return e
	}
	owned := map[Mapping]bool{}
	for _, mapping := range known {
		owned[mapping] = true
	}
	for mapping := range entries {
		if !owned[mapping] {
			return failure("hosts_ownership_unknown")
		}
	}
	return nil
}

// The file preview compares validated images. Reference changes can differ
// when the existing block needs repair or several routes share a mapping.
func fileMappingChanges(before, after []byte) []FileMappingChange {
	previous, beforeErr := managedMappings(before)
	next, afterErr := managedMappings(after)
	if beforeErr != nil || afterErr != nil {
		return nil
	}
	changes := []FileMappingChange{}
	for mapping := range previous {
		if !next[mapping] {
			changes = append(changes, FileMappingChange{Action: "remove", Mapping: mapping})
		}
	}
	for mapping := range next {
		if !previous[mapping] {
			changes = append(changes, FileMappingChange{Action: "add", Mapping: mapping})
		}
	}
	sort.Slice(changes, func(i, j int) bool {
		a, b := changes[i], changes[j]
		if a.Action != b.Action {
			return a.Action == "remove"
		}
		if a.Host != b.Host {
			return a.Host < b.Host
		}
		return a.Address < b.Address
	})
	return changes
}

// Render preserves external bytes and never takes ownership of an existing
// external mapping. Conflicts fail before writing or requesting permission.
func Render(before []byte, mappings []Mapping) ([]byte, *protocol.Error) {
	outside, _, e := split(before)
	if e != nil {
		return nil, e
	}
	wanted := map[string]string{}
	for _, m := range mappings {
		ip, e := netip.ParseAddr(m.Address)
		if e != nil || !ip.IsLoopback() || !network.ValidHost(m.Host) {
			return nil, failure("invalid_argument")
		}
		if old, ok := wanted[m.Host]; ok && old != m.Address {
			return nil, failure("hosts_conflict")
		}
		wanted[m.Host] = m.Address
	}
	external := map[string]bool{}
	for _, line := range strings.Split(string(outside), "\n") {
		text, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(text)
		if len(fields) < 2 {
			continue
		}
		for _, host := range fields[1:] {
			if address, ok := wanted[strings.ToLower(host)]; ok {
				ip, err := netip.ParseAddr(fields[0])
				target, _ := netip.ParseAddr(address)
				if err != nil || ip.Unmap() != target.Unmap() {
					return nil, failure("hosts_conflict")
				}
				external[strings.ToLower(host)] = true
			}
		}
	}
	for host := range external {
		delete(wanted, host)
	}
	if len(wanted) == 0 {
		return outside, nil
	}
	names := make([]string, 0, len(wanted))
	for host := range wanted {
		names = append(names, host)
	}
	sort.Strings(names)
	newline := "\n"
	if bytes.Contains(before, []byte("\r\n")) {
		newline = "\r\n"
	}
	var block strings.Builder
	block.WriteString(begin + newline)
	for _, host := range names {
		block.WriteString(wanted[host] + "\t" + host + newline)
	}
	block.WriteString(end + newline)
	if len(outside) > 0 && outside[len(outside)-1] != '\n' {
		outside = append(outside, []byte(newline)...)
	}
	if len(outside)+block.Len() > maxHostsSize {
		return nil, failure("invalid_argument")
	}
	return append(outside, []byte(block.String())...), nil
}
