// Package valuesync compares vault values with the copy an external provider
// holds and decides what a pull or push may change. It also encodes the links
// and records this needs. It knows no particular provider and no command.
package valuesync

// State describes one key before a command changes it.
type State string

const (
	VaultOnly     State = "vault_only"
	RemoteOnly    State = "remote_only"
	SameName      State = "same_name" // on both sides, but not shared
	InSync        State = "in_sync"
	VaultChanged  State = "vault_changed"
	RemoteChanged State = "remote_changed"
	Conflict      State = "conflict"
	RemoteDeleted State = "remote_deleted"
	VaultDeleted  State = "vault_deleted"
	Absent        State = "absent"
	NoChange      State = "unchanged" // shared; the vault still holds what was last synced
	Unknown       State = "unknown"   // shared, but the two sides could not be compared
)

// Observation holds what is known about one key. A comparison is meaningful
// only when both of its sides exist.
type Observation struct {
	Vault, Remote  bool // the key has a value there
	Shared         bool // a record of the last synced value exists
	Equal          bool // the vault and remote values are equal
	VaultAsSynced  bool // the vault value equals the last synced value
	RemoteAsSynced bool // the remote value equals the last synced value
}

// State classifies the observation. Equal values are in sync whatever the
// record says: an interrupted command may have saved a value but not its record.
func (o Observation) State() State {
	switch {
	case !o.Vault && !o.Remote:
		return Absent
	case !o.Shared && o.Vault && o.Remote:
		return SameName
	case !o.Shared && o.Vault:
		return VaultOnly
	case !o.Shared:
		return RemoteOnly
	case !o.Remote:
		return RemoteDeleted
	case !o.Vault:
		return VaultDeleted
	case o.Equal:
		return InSync
	case o.VaultAsSynced:
		return RemoteChanged
	case o.RemoteAsSynced:
		return VaultChanged
	}
	return Conflict
}
