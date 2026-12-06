package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

var ErrRecoveryUnverified = errors.New("execution recovery identity is unverified")

// RecoveryScope is a boot-local witness for one process group. It is held in
// private execution storage so recovery can be interrupted and retried.
type RecoveryScope struct {
	Boot             string           `json:"boot"`
	Namespace        string           `json:"pid_namespace,omitempty"`
	Session          int              `json:"session"`
	Group            int              `json:"group"`
	Members          []recoveryMember `json:"members"`
	ExclusiveSession bool             `json:"exclusive_session,omitempty"`
}

type recoveryMember struct {
	PID      int    `json:"pid"`
	Identity uint64 `json:"identity"`
	Version  uint32 `json:"version,omitempty"`
	group    int
	born     time.Time
	uid      int
}

func (scope RecoveryScope) OwnsPID(pid int) bool {
	for _, member := range scope.Members {
		if member.PID == pid {
			current, session, err := recoveryIdentity(pid)
			return err == nil && current.sameProcess(member) && current.group == scope.Group && session == scope.Session && current.uid == os.Geteuid()
		}
	}
	return false
}

func (scope RecoveryScope) includes(member recoveryMember) bool {
	for _, previous := range scope.Members {
		if previous.sameProcess(member) {
			return true
		}
	}
	return false
}

func (member recoveryMember) sameProcess(other recoveryMember) bool {
	return member.PID == other.PID && member.Identity == other.Identity && member.Version == other.Version
}

// CaptureRecoveryScope records the direct child's identity while the launching
// controller still holds it unreaped, before acknowledging the spawn.
func CaptureRecoveryScope(pid int) (RecoveryScope, error) {
	boot, err := recoveryBoot()
	if err != nil {
		return RecoveryScope{}, err
	}
	namespace, err := recoveryNamespace()
	if err != nil {
		return RecoveryScope{}, err
	}
	m, session, err := recoveryIdentity(pid)
	if err != nil {
		return RecoveryScope{}, err
	}
	if pid <= 1 || m.group != pid || m.Identity == 0 || m.uid != os.Geteuid() || session <= 0 {
		return RecoveryScope{}, ErrRecoveryUnverified
	}
	return RecoveryScope{Boot: boot, Namespace: namespace, Session: session, Group: pid, Members: []recoveryMember{m}}, nil
}

// InspectManagedRecovery uses the dedicated session of a detached supervisor.
// A legacy claim identifies the supervisor incarnation. An app group leader
// already born at recorded startup ties a surviving group to that launch.
func InspectManagedRecovery(ctx context.Context, session int, ownerIdentity string, created, started time.Time) (RecoveryScope, error) {
	if session <= 1 || session == os.Getpid() {
		return RecoveryScope{}, ErrRecoveryUnverified
	}
	boot, err := recoveryBoot()
	if err != nil {
		return RecoveryScope{}, err
	}
	namespace, err := recoveryNamespace()
	if err != nil {
		return RecoveryScope{}, err
	}
	scope := RecoveryScope{Boot: boot, Namespace: namespace, Session: session, ExclusiveSession: true}
	ownerBoot, ownerBorn, err := legacyRecoveryBirth(ownerIdentity)
	if err != nil {
		return RecoveryScope{}, err
	}
	if ownerBoot != "" && ownerBoot != boot {
		scope.Boot = ownerBoot
		return scope, nil
	}
	if ownerBorn.Before(created.Add(-recoveryBirthResolution)) || ownerBorn.After(started) || started.After(time.Now()) {
		return RecoveryScope{}, ErrRecoveryUnverified
	}
	members, err := recoveryMembers(ctx, session, 0)
	if err != nil || len(members) == 0 {
		return scope, err
	}
	group := members[0].group
	if group <= 1 || group == session {
		return RecoveryScope{}, ErrRecoveryUnverified
	}
	witness := false
	for _, m := range members {
		if !allowedRecoveryMember(m, group) || m.PID == session {
			return RecoveryScope{}, ErrRecoveryUnverified
		}
		if m.PID == group && !m.born.Before(ownerBorn.Add(-recoveryBirthResolution)) && !m.born.After(started) {
			witness = true
		}
	}
	if !witness {
		return RecoveryScope{}, ErrRecoveryUnverified
	}
	scope.Group, scope.Members = group, members
	return scope, nil
}

func allowedRecoveryMember(member recoveryMember, group int) bool {
	return member.group == group && member.PID > 1 && member.PID != os.Getpid() && member.uid == os.Geteuid() && member.Identity != 0
}

func (scope RecoveryScope) Recheck(ctx context.Context) (RecoveryScope, error) {
	if scope.Session <= 0 || scope.ExclusiveSession && scope.Session == 1 || scope.Boot == "" || scope.Group <= 1 && !(scope.Group == 0 && scope.ExclusiveSession) {
		return RecoveryScope{}, fmt.Errorf("invalid group record: %w", ErrRecoveryUnverified)
	}
	boot, err := recoveryBoot()
	if err != nil {
		return RecoveryScope{}, err
	}
	current := scope
	current.Members = nil
	if boot != scope.Boot {
		return current, nil
	}
	namespace, err := recoveryNamespace()
	if err != nil {
		return RecoveryScope{}, err
	}
	if namespace != scope.Namespace {
		return RecoveryScope{}, fmt.Errorf("PID namespace changed: %w", ErrRecoveryUnverified)
	}
	queryGroup := scope.Group
	if scope.ExclusiveSession {
		queryGroup = 0
	}
	members, err := recoveryMembers(ctx, scope.Session, queryGroup)
	if err != nil {
		return current, fmt.Errorf("inspect session %d group %d: %w", scope.Session, queryGroup, err)
	}
	if len(members) == 0 {
		return current, nil
	}
	witness := false
	for _, member := range members {
		if !allowedRecoveryMember(member, scope.Group) || scope.ExclusiveSession && member.PID == scope.Session {
			return RecoveryScope{}, fmt.Errorf("unexpected group or owner for PID %d: %w", member.PID, ErrRecoveryUnverified)
		}
		witness = witness || scope.includes(member)
	}
	if !witness {
		return RecoveryScope{}, fmt.Errorf("no saved process remains in the group: %w", ErrRecoveryUnverified)
	}
	current.Members = members
	return current, nil
}

// StopRecoveredGroup advances only while a member from the previous verified
// snapshot still anchors the group. Every signal targets an OS incarnation.
func StopRecoveredGroup(ctx context.Context, scope RecoveryScope, save func(RecoveryScope) error) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	deadline := time.Now().Add(3 * time.Second)
	changed, quiet := false, false
	type identity struct {
		pid     int
		birth   uint64
		version uint32
	}
	sent := map[identity]bool{}
	tick := time.NewTicker(80 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return changed, err
		}
		current, err := scope.Recheck(ctx)
		if err != nil {
			return changed, err
		}
		if len(current.Members) == 0 {
			if quiet {
				return changed, nil
			}
			quiet = true
		} else {
			quiet = false
			force := time.Now().After(deadline)
			var pending []recoveryMember
			for _, m := range current.Members {
				forced, signalled := sent[identity{m.PID, m.Identity, m.Version}]
				if !signalled || force && !forced {
					pending = append(pending, m)
				}
			}
			if len(pending) != 0 {
				if err := save(current); err != nil {
					return changed, err
				}
				scope = current
				for _, m := range pending {
					if err := ctx.Err(); err != nil {
						return changed, err
					}
					delivered, err := signalRecoveryMember(scope, m, force)
					changed = changed || delivered
					if err != nil {
						return changed, err
					}
					sent[identity{m.PID, m.Identity, m.Version}] = force
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}
