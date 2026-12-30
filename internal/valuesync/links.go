package valuesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"sort"

	"github.com/jinyongp/devtools/internal/vault"
)

// LinksDirectory holds one file per profile ID below the data root. Older
// devtools reject unknown fields in a profile's values, so links live here.
const LinksDirectory = "value-links"

const linksFormat = 1

// LinksPath is the data-root relative path of a profile's links.
func LinksPath(profileID string) string { return LinksDirectory + "/" + profileID + ".json" }

// Remote is the place at a provider that one environment is linked to.
type Remote struct {
	Host      string `json:"host"`
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	Name      string `json:"name"`
	Env       string `json:"env"`
	Path      string `json:"path"`
}

// Fingerprint identifies a value without keeping it.
type Fingerprint [sha256.Size]byte

func FingerprintOf(value string) Fingerprint { return sha256.Sum256([]byte(value)) }

// Link connects one Devtools environment to one remote. Its records name the
// shared keys and hold the fingerprint of each last synced value.
type Link struct {
	Provider     string
	Env          string
	Remote       Remote
	LastSyncedAt int64
	Records      map[string]Fingerprint
}

// Links are all links of one profile. A provider has one link per environment.
type Links []Link

// Find returns the provider's link for env, or nil.
func (l Links) Find(provider, env string) *Link {
	for i := range l {
		if l[i].Provider == provider && l[i].Env == env {
			return &l[i]
		}
	}
	return nil
}

// Without returns the links that do not match drop.
func (l Links) Without(drop func(Link) bool) Links {
	kept := Links{}
	for _, link := range l {
		if !drop(link) {
			kept = append(kept, link)
		}
	}
	return kept
}

// Observe compares one key of the link. A nil value means that side has none.
func (l Link) Observe(key string, vaultValue, remoteValue *string) Observation {
	record, shared := l.Records[key]
	return Observation{
		Vault: vaultValue != nil, Remote: remoteValue != nil, Shared: shared,
		Equal:          vaultValue != nil && remoteValue != nil && *vaultValue == *remoteValue,
		VaultAsSynced:  shared && vaultValue != nil && FingerprintOf(*vaultValue) == record,
		RemoteAsSynced: shared && remoteValue != nil && FingerprintOf(*remoteValue) == record,
	}
}

// Summary is the readable part of a link. It needs no key, so a locked vault
// can still show where values go. Only Open confirms that it is unchanged.
type Summary struct {
	Provider     string   `json:"provider"`
	Env          string   `json:"env"`
	Remote       Remote   `json:"remote"`
	LastSyncedAt int64    `json:"last_synced_at"`
	Keys         []string `json:"keys"`
}

type linksFile struct {
	Format    int       `json:"value_links_format"`
	ProfileID string    `json:"profile_id"`
	Links     []Summary `json:"links"`
	Sealed    []byte    `json:"sealed"`
}

type sealedLink struct {
	Summary
	Fingerprints [][]byte `json:"fingerprints"` // in the order of Keys
}

func (l Links) seal() []sealedLink {
	result := make([]sealedLink, 0, len(l))
	for _, link := range l {
		entry := sealedLink{Summary: Summary{Provider: link.Provider, Env: link.Env, Remote: link.Remote, LastSyncedAt: link.LastSyncedAt, Keys: []string{}}, Fingerprints: [][]byte{}}
		for key := range link.Records {
			entry.Keys = append(entry.Keys, key)
		}
		sort.Strings(entry.Keys)
		for _, key := range entry.Keys {
			record := link.Records[key]
			entry.Fingerprints = append(entry.Fingerprints, record[:])
		}
		result = append(result, entry)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Provider != result[j].Provider {
			return result[i].Provider < result[j].Provider
		}
		return result[i].Env < result[j].Env
	})
	return result
}

// Equal reports whether both hold the same links and records.
func (l Links) Equal(other Links) bool {
	left, leftErr := json.Marshal(l.seal())
	right, rightErr := json.Marshal(other.seal())
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

func summaries(links []sealedLink) []Summary {
	result := make([]Summary, 0, len(links))
	for _, link := range links {
		result = append(result, link.Summary)
	}
	return result
}

// Seal encodes the links of one profile. The sealed part repeats the readable
// part, so a changed destination cannot redirect a later push.
func (l Links) Seal(ctx context.Context, master *vault.Material, vaultID, profileID string) ([]byte, error) {
	sealed := l.seal()
	for i, link := range sealed {
		if link.Provider == "" || i > 0 && link.Provider == sealed[i-1].Provider && link.Env == sealed[i-1].Env {
			return nil, vault.ErrInvalid
		}
	}
	raw, err := json.Marshal(sealed)
	if err != nil {
		return nil, vault.ErrInvalid
	}
	plain := vault.NewMaterial(raw)
	clear(raw)
	defer plain.Destroy()
	body, err := vault.SealProtected(ctx, master, vaultID, profileID, vault.MaterialValueLinks, plain)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(linksFile{Format: linksFormat, ProfileID: profileID, Links: summaries(sealed), Sealed: body})
	if err != nil {
		return nil, vault.ErrInvalid
	}
	if len(data) > vault.MaxDocumentBytes {
		return nil, vault.ErrTooLarge
	}
	return data, nil
}

func decodeLinks(data []byte, profileID string) (linksFile, error) {
	var file linksFile
	if err := vault.StrictDecode(data, &file); err != nil {
		return file, err
	}
	if file.Format != linksFormat {
		return file, vault.ErrInvalid
	}
	if file.ProfileID != profileID {
		return file, vault.ErrIntegrity
	}
	return file, nil
}

// Inspect returns the readable part without a key.
func Inspect(data []byte, profileID string) ([]Summary, error) {
	file, err := decodeLinks(data, profileID)
	return file.Links, err
}

// Open authenticates the links and returns them with their records.
func Open(ctx context.Context, master *vault.Material, vaultID, profileID string, data []byte) (Links, error) {
	file, err := decodeLinks(data, profileID)
	if err != nil {
		return nil, err
	}
	plain, err := vault.OpenProtected(ctx, master, vaultID, profileID, vault.MaterialValueLinks, file.Sealed)
	if err != nil {
		return nil, err
	}
	defer plain.Destroy()
	raw := plain.CopyBytes()
	defer clear(raw)
	var sealed []sealedLink
	if err = vault.StrictDecode(raw, &sealed); err != nil {
		return nil, err
	}
	readable, readableErr := json.Marshal(file.Links)
	expected, expectedErr := json.Marshal(summaries(sealed))
	if readableErr != nil || expectedErr != nil || !bytes.Equal(readable, expected) {
		return nil, vault.ErrIntegrity
	}
	links := Links{}
	for _, entry := range sealed {
		if len(entry.Keys) != len(entry.Fingerprints) {
			return nil, vault.ErrIntegrity
		}
		link := Link{Provider: entry.Provider, Env: entry.Env, Remote: entry.Remote, LastSyncedAt: entry.LastSyncedAt, Records: map[string]Fingerprint{}}
		for i, key := range entry.Keys {
			if len(entry.Fingerprints[i]) != sha256.Size {
				return nil, vault.ErrIntegrity
			}
			link.Records[key] = Fingerprint(entry.Fingerprints[i])
		}
		links = append(links, link)
	}
	return links, nil
}
