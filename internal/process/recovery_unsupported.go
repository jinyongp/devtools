//go:build !linux && !darwin

package process

import (
	"context"
	"time"
)

const recoveryBirthResolution = time.Microsecond

func recoveryBoot() (string, error)      { return "", ErrRecoveryUnverified }
func recoveryNamespace() (string, error) { return "", ErrRecoveryUnverified }

func legacyRecoveryBirth(string) (string, time.Time, error) {
	return "", time.Time{}, ErrRecoveryUnverified
}

func recoveryMembers(context.Context, int, int) ([]recoveryMember, error) {
	return nil, ErrRecoveryUnverified
}
func recoveryIdentity(int) (recoveryMember, int, error) {
	return recoveryMember{}, 0, ErrRecoveryUnverified
}

func signalRecoveryMember(RecoveryScope, recoveryMember, bool) (bool, error) {
	return false, ErrRecoveryUnverified
}
