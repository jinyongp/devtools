package terminal

import (
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
)

// The Darwin libc ABI uses a 32-bit sigset_t and these mask operations.
const (
	sigBlock   = 1
	sigSetMask = 3
)

type pthreadSigmask func(how int32, set, old *uint32) int32

var loadPthreadSigmask = sync.OnceValues(func() (pthreadSigmask, error) {
	address, err := purego.Dlsym(purego.RTLD_DEFAULT, "pthread_sigmask")
	if err != nil {
		return nil, err
	}
	var mask pthreadSigmask
	purego.RegisterFunc(&mask, address)
	return mask, nil
})

func blockSIGTTOU() (func() error, error) {
	mask, err := loadPthreadSigmask()
	if err != nil {
		return nil, err
	}
	set, old := uint32(1)<<(syscall.SIGTTOU-1), uint32(0)
	if code := mask(sigBlock, &set, &old); code != 0 {
		return nil, syscall.Errno(code)
	}
	return func() error {
		if code := mask(sigSetMask, &old, nil); code != 0 {
			return syscall.Errno(code)
		}
		return nil
	}, nil
}
