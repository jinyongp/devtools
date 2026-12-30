package process

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"runtime"
	"strconv"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

type servedInputs struct {
	paths   []string
	cancel  context.CancelFunc
	writers sync.WaitGroup
}

func serveInputs(ctx context.Context, inputs [][]byte) (*servedInputs, context.Context, error) {
	serving, cancel := context.WithCancel(ctx)
	s := &servedInputs{cancel: cancel}
	name := make([]byte, 16)
	if _, err := rand.Read(name); err != nil {
		cancel()
		return nil, nil, err
	}
	for i, data := range inputs {
		path := `\\.\pipe\devtools-input-` + hex.EncodeToString(name) + "-" + strconv.Itoa(i)
		pipe, err := newInputPipe(path)
		if err != nil {
			s.close()
			return nil, nil, err
		}
		s.paths = append(s.paths, path)
		s.writers.Go(func() { serveInput(serving, pipe, path, data) })
	}
	return s, ctx, nil
}

func (s *servedInputs) close() {
	s.cancel()
	s.writers.Wait()
}

// newInputPipe creates a pipe that only this user can read, once.
func newInputPipe(path string) (windows.Handle, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + user.User.Sid.String() + ")(A;;GA;;;SY)")
	if err != nil {
		return 0, err
	}
	attributes := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: descriptor}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	pipe, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_OUTBOUND|windows.FILE_FLAG_OVERLAPPED|windows.FILE_FLAG_FIRST_PIPE_INSTANCE, windows.PIPE_TYPE_BYTE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 64<<10, 0, 0, &attributes)
	runtime.KeepAlive(descriptor)
	return pipe, err
}

func serveInput(ctx context.Context, pipe windows.Handle, path string, data []byte) {
	if err := awaitInputReader(ctx, pipe); err != nil {
		_ = windows.CloseHandle(pipe)
		return
	}
	file := os.NewFile(uintptr(pipe), path)
	stop := context.AfterFunc(ctx, func() { _ = file.Close() })
	defer func() {
		if stop() {
			_ = file.Close()
		}
	}()
	if _, err := file.Write(data); err == nil {
		// Closing the pipe would drop what the command has not read yet.
		// This returns when it has read everything, or is gone.
		_ = file.Sync()
	}
}

func awaitInputReader(ctx context.Context, pipe windows.Handle) error {
	connected, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(connected)
	canceled, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(canceled)
	signaled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(signaled); _ = windows.SetEvent(canceled) })
	defer func() {
		if !stop() {
			<-signaled
		}
	}()
	overlapped := windows.Overlapped{HEvent: connected}
	var pin runtime.Pinner
	pin.Pin(&overlapped)
	defer pin.Unpin()
	switch err = windows.ConnectNamedPipe(pipe, &overlapped); {
	case err == nil, errors.Is(err, windows.ERROR_PIPE_CONNECTED):
		return nil
	case !errors.Is(err, windows.ERROR_IO_PENDING):
		return err
	}
	var count uint32
	event, err := windows.WaitForMultipleObjects([]windows.Handle{connected, canceled}, false, windows.INFINITE)
	if err == nil && event == windows.WAIT_OBJECT_0 {
		return windows.GetOverlappedResult(pipe, &overlapped, &count, false)
	}
	_ = windows.CancelIoEx(pipe, &overlapped)
	if windows.GetOverlappedResult(pipe, &overlapped, &count, true) == nil {
		return nil // the command connected in the meantime
	}
	return errors.Join(context.Canceled, err)
}
