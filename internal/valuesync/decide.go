package valuesync

// Operation is one command with its key selection.
type Operation int

const (
	Pull       Operation = iota // keys that are shared or only remote
	Push                        // shared keys
	PullKey                     // named keys
	PushKey                     // named keys
	PushDelete                  // named keys, removed from the remote
	Unlink                      // named keys, no longer shared
)

// Action is what a command does with one key.
type Action string

const (
	Add       Action = "add"
	Update    Action = "update"
	Share     Action = "share" // equal values; only the record is saved
	Delete    Action = "delete"
	Unshare   Action = "unshare"
	Unchanged Action = "unchanged"
	Stop      Action = "conflict" // both sides differ and nobody chose one
	Reject    Action = "reject"   // the command does not apply to this key
	Skip      Action = "skip"     // the value cannot be stored, so the key is left out
)

// Reason explains a Reject or a Skip.
type Reason string

const (
	NotInRemote  Reason = "not_in_remote"
	NotInVault   Reason = "not_in_vault"
	Inherited    Reason = "inherited" // the environment only takes the value over from common
	NotShared    Reason = "not_shared"
	StillInVault Reason = "key_still_in_vault"

	InvalidName  Reason = "invalid_name"  // not usable as an environment variable
	InvalidValue Reason = "invalid_value" // contains a NUL byte
	ValueHidden  Reason = "value_hidden"  // the account may not read the value

	EmptyValue      Reason = "empty_value"      // the provider has no empty values
	OuterWhitespace Reason = "outer_whitespace" // the provider would remove it
	Reference       Reason = "reference"        // the provider would replace a part of it
	RemoteReference Reason = "remote_reference" // pushing would replace a reference by its result
	Imported        Reason = "imported"         // the value belongs to another place
	Expired         Reason = "expired"
)

// Record is what a command does with the record of the last synced value.
type Record int

const (
	KeepRecord Record = iota
	SaveRecord        // both sides now hold this value
	DropRecord        // the key is no longer shared
)

// Decision is the outcome for one key. A command applies nothing when any of
// its keys gets Stop or Reject.
type Decision struct {
	State  State
	Action Action
	Reason Reason
	Record Record
}

// Blocked reports whether the decision stops the whole command.
func (d Decision) Blocked() bool { return d.Action == Stop || d.Action == Reject }

// Decide returns what op does with one key. Only overwrite may replace or
// delete a value that changed since the last sync.
func Decide(op Operation, o Observation, overwrite bool) Decision {
	state := o.State()
	action, reason := Unchanged, Reason("")
	switch op {
	case Pull:
		switch state {
		case RemoteOnly:
			action = Add
		case RemoteChanged:
			action = Update
		case Conflict:
			action = Stop
		}
	case Push:
		switch state {
		case VaultChanged:
			action = Update
		case Conflict:
			action = Stop
		}
	case PullKey:
		action, reason = copyNamed(o, o.Remote, o.Vault, state == RemoteChanged || overwrite, NotInRemote)
	case PushKey:
		action, reason = copyNamed(o, o.Vault, o.Remote, state == VaultChanged || overwrite, NotInVault)
	case PushDelete:
		switch {
		case state == Absent:
			action, reason = Reject, NotInRemote
		case !o.Shared:
			action, reason = Reject, NotShared
		case o.Vault:
			action, reason = Reject, StillInVault
		case o.RemoteAsSynced || overwrite:
			action = Delete
		default:
			action = Stop
		}
	case Unlink:
		// Unlinking asks the provider nothing, so Remote may be unknown here.
		switch {
		case !o.Shared:
			action, reason = Reject, NotShared
		case !o.Vault:
			// Without its record, the next pull would bring a deleted key back.
			action, reason = Reject, NotInVault
		default:
			action = Unshare
		}
	}
	return Decision{State: state, Action: action, Reason: reason, Record: o.record(op, state, action)}
}

// copyNamed copies one named key from its source side to its target side.
func copyNamed(o Observation, inSource, inTarget, replace bool, missing Reason) (Action, Reason) {
	switch {
	case !inSource:
		return Reject, missing
	case !inTarget:
		return Add, ""
	case o.Equal && o.Shared:
		return Unchanged, ""
	case o.Equal:
		return Share, ""
	case replace:
		return Update, ""
	}
	return Stop, ""
}

func (o Observation) record(op Operation, state State, action Action) Record {
	switch action {
	case Add, Update, Share:
		return SaveRecord
	case Delete, Unshare:
		return DropRecord
	case Unchanged:
		// Both sides reached the same value, or lost the key, without a sync.
		if state == InSync && !(o.VaultAsSynced && o.RemoteAsSynced) {
			return SaveRecord
		}
		if state == Absent && o.Shared {
			return DropRecord
		}
	}
	return KeepRecord
}
