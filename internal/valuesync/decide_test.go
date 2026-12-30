package valuesync

import (
	"fmt"
	"strings"
	"testing"
)

// key is one key on both sides. An empty string means the side has no value,
// and an empty record means the key is not shared.
type key struct{ vault, remote, record string }

func (k key) observe() Observation {
	return Observation{
		Vault: k.vault != "", Remote: k.remote != "", Shared: k.record != "",
		Equal:          k.vault == k.remote,
		VaultAsSynced:  k.vault == k.record,
		RemoteAsSynced: k.remote == k.record,
	}
}

// apply performs a decision the way a finished command would.
func (k key) apply(op Operation, d Decision) key {
	toVault := op == Pull || op == PullKey
	switch d.Action {
	case Add, Update:
		if toVault {
			k.vault = k.remote
		} else {
			k.remote = k.vault
		}
	case Delete:
		k.remote = ""
	}
	switch d.Record {
	case SaveRecord:
		k.record = k.vault
	case DropRecord:
		k.record = ""
	}
	return k
}

// every returns all combinations of three values, absence and no record.
func every() []key {
	var all []key
	sides := []string{"", "a", "b", "c"}
	for _, vault := range sides {
		for _, remote := range sides {
			for _, record := range sides {
				all = append(all, key{vault, remote, record})
			}
		}
	}
	return all
}

type command struct {
	name      string
	op        Operation
	overwrite bool
}

var commands = []command{
	{"pull", Pull, false}, {"push", Push, false},
	{"pull --key", PullKey, false}, {"push --key", PushKey, false},
	{"pull --key --overwrite", PullKey, true}, {"push --key --overwrite", PushKey, true},
	{"push --delete", PushDelete, false}, {"unlink --key", Unlink, false},
}

// commandTable is the confirmed table: one row per state, one column per
// command. "=" leaves the key alone, "-" rejects it, "!" stops the command,
// and "=!" stops it unless both values are equal. Other cells name the next
// state, with the side whose value both sides then hold.
const commandTable = `
absent         | = | = | - | - | - | - | - | -
vault_only     | = | = | - | in_sync vault | - | in_sync vault | - | -
remote_only    | in_sync remote | = | in_sync remote | - | in_sync remote | - | - | -
same_name      | = | = | =! | =! | in_sync remote | in_sync vault | - | -
in_sync        | = | = | = | = | in_sync remote | in_sync vault | - | same_name
vault_changed  | = | in_sync vault | ! | in_sync vault | in_sync remote | in_sync vault | - | same_name
remote_changed | in_sync remote | = | in_sync remote | ! | in_sync remote | in_sync vault | - | same_name
conflict       | ! | ! | ! | ! | in_sync remote | in_sync vault | - | same_name
remote_deleted | = | = | - | in_sync vault | - | in_sync vault | - | vault_only
vault_deleted  | = | = | in_sync remote | - | in_sync remote | - | absent! | -
`

func rows(t *testing.T, table string, columns int) map[State][]string {
	t.Helper()
	result := map[State][]string{}
	for _, line := range strings.Split(strings.TrimSpace(table), "\n") {
		cells := strings.Split(line, "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if len(cells) != columns+1 {
			t.Fatalf("row %q has %d cells", line, len(cells)-1)
		}
		result[State(cells[0])] = cells[1:]
	}
	if len(result) != 10 {
		t.Fatalf("table has %d states", len(result))
	}
	return result
}

func TestCommandTable(t *testing.T) {
	table := rows(t, commandTable, len(commands))
	checked := map[string]bool{}
	for _, before := range every() {
		o := before.observe()
		for column, c := range commands {
			cell := table[o.State()][column]
			d := Decide(c.op, o, c.overwrite)
			after := before.apply(c.op, d)
			name := fmt.Sprintf("%s %+v (%s)", c.name, before, o.State())
			checked[string(o.State())+c.name] = true
			switch {
			case cell == "-":
				if d.Action != Reject || d.Reason == "" || after != before {
					t.Errorf("%s: %+v, want a rejected key", name, d)
				}
			case cell == "!", cell == "=!" && before.vault != before.remote, cell == "absent!" && before.remote != before.record:
				if d.Action != Stop || after != before {
					t.Errorf("%s: %+v, want a stopped command", name, d)
				}
			case cell == "=":
				if d.Action != Unchanged || after.vault != before.vault || after.remote != before.remote || after.observe().State() != o.State() {
					t.Errorf("%s: %+v became %+v, want no change", name, d, after)
				}
			default:
				want, side, _ := strings.Cut(strings.TrimSuffix(strings.Replace(cell, "=!", "in_sync vault", 1), "!"), " ")
				if d.Blocked() || after.observe().State() != State(want) {
					t.Errorf("%s: %+v became %+v, want %s", name, d, after, want)
				}
				if want := map[string]string{"vault": before.vault, "remote": before.remote}[side]; side != "" && (after.vault != want || after.remote != want || after.record != want) {
					t.Errorf("%s: %+v, want both sides and the record to hold the %s value", name, after, side)
				}
				if c.op == Unlink && (after.vault != before.vault || after.remote != before.remote) {
					t.Errorf("%s changed a value: %+v", name, after)
				}
			}
		}
	}
	if len(checked) != 10*len(commands) {
		t.Errorf("checked %d of %d cells", len(checked), 10*len(commands))
	}
}

// changeTable is the confirmed table for changes outside a sync. "." cannot
// happen. A slash lists every state the change may lead to.
const changeTable = `
absent         | vault_only | . | remote_only | .
vault_only     | vault_only | absent | same_name | .
remote_only    | same_name | . | remote_only | absent
same_name      | same_name | remote_only | same_name | vault_only
in_sync        | vault_changed | vault_deleted | remote_changed | remote_deleted
vault_changed  | vault_changed | vault_deleted | in_sync/conflict | remote_deleted
remote_changed | in_sync/conflict | vault_deleted | remote_changed | remote_deleted
conflict       | in_sync/conflict | vault_deleted | in_sync/conflict | remote_deleted
remote_deleted | remote_deleted | absent | in_sync/remote_changed/conflict | .
vault_deleted  | in_sync/vault_changed/conflict | . | vault_deleted | absent
`

// Restoring the last synced value counts as no change, so the table lists only
// where a new value leads. The restored value is checked separately.
func TestChangeTable(t *testing.T) {
	table := rows(t, changeTable, 4)
	seen := map[string]bool{}
	for _, before := range every() {
		state := before.observe().State()
		if state == Absent && before.record != "" || state == InSync && before.vault != before.record {
			continue // left over until the next sync; covered below
		}
		for column := 0; column < 4; column++ {
			vaultSide, remove := column < 2, column%2 == 1
			current := before.remote
			if vaultSide {
				current = before.vault
			}
			cell := table[state][column]
			if remove && current == "" {
				if cell != "." {
					t.Errorf("%s has nothing to remove in column %d", state, column)
				}
				continue
			}
			for _, value := range []string{"a", "b", "c", "d"} {
				if remove {
					value = ""
				} else if value == current {
					continue
				}
				after := before
				if vaultSide {
					after.vault = value
				} else {
					after.remote = value
				}
				got := after.observe().State()
				if value != "" && value == before.record {
					// Back to the synced value: the side counts as unchanged.
					if got == Conflict || vaultSide && got == VaultChanged || !vaultSide && got == RemoteChanged {
						t.Errorf("%+v to %+v: %s although the value was restored", before, after, got)
					}
					continue
				}
				if !strings.Contains("/"+cell+"/", "/"+string(got)+"/") {
					t.Errorf("%s %+v to %+v: %s, want %s", state, before, after, got, cell)
				}
				seen[fmt.Sprint(state, column, got)] = true
			}
		}
	}
	for state, cells := range table {
		for column, cell := range cells {
			for _, want := range strings.Split(cell, "/") {
				if want != "." && !seen[fmt.Sprint(state, column, want)] {
					t.Errorf("%s column %d never reached %s", state, column, want)
				}
			}
		}
	}
}

// A sync that finds equal values or a key gone from both sides repairs the
// record, so later changes are compared with the right value.
func TestSyncRepairsRecord(t *testing.T) {
	for _, op := range []Operation{Pull, Push} {
		if d := Decide(op, key{"b", "b", "a"}.observe(), false); d.Action != Unchanged || d.Record != SaveRecord {
			t.Errorf("equal values: %+v", d)
		}
		if d := Decide(op, key{"a", "a", "a"}.observe(), false); d.Record != KeepRecord {
			t.Errorf("synced value: %+v", d)
		}
		if d := Decide(op, key{"", "", "a"}.observe(), false); d.Action != Unchanged || d.Record != DropRecord {
			t.Errorf("key gone from both sides: %+v", d)
		}
	}
}

// Unlinking must decide the same without asking the provider.
func TestUnlinkIgnoresRemote(t *testing.T) {
	for _, k := range every() {
		o := k.observe()
		full := Decide(Unlink, o, false)
		o.Remote, o.Equal, o.RemoteAsSynced = false, false, false
		local := Decide(Unlink, o, false)
		if full.Action != local.Action || full.Reason != local.Reason || full.Record != local.Record {
			t.Errorf("%+v: %+v with the remote, %+v without", k, full, local)
		}
	}
}

func TestChangedValuesNeedAChoice(t *testing.T) {
	for _, before := range every() {
		for _, c := range commands {
			d := Decide(c.op, before.observe(), c.overwrite)
			after := before.apply(c.op, d)
			name := fmt.Sprintf("%s %+v to %+v", c.name, before, after)
			if d.Blocked() && after != before {
				t.Errorf("%s: a blocked key changed", name)
			}
			if c.overwrite {
				continue
			}
			if before.vault != "" && after.vault != before.vault && before.vault != before.record {
				t.Errorf("%s: replaced a changed vault value", name)
			}
			if before.remote != "" && after.remote != before.remote && before.remote != before.record {
				t.Errorf("%s: replaced a changed remote value", name)
			}
			if (c.op == Pull || c.op == Push) && before.vault != "" && before.record == "" && after != before {
				t.Errorf("%s: touched a vault key that is not shared", name)
			}
		}
	}
}
