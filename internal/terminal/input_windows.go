package terminal

import (
	"context"
	"io"
	"os"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var consoleKernel = windows.NewLazySystemDLL("kernel32.dll")
var peekConsoleInput = consoleKernel.NewProc("PeekConsoleInputW")
var readConsoleInput = consoleKernel.NewProc("ReadConsoleInputW")
var flushConsoleInput = consoleKernel.NewProc("FlushConsoleInputBuffer")

// INPUT_RECORD contains a KEY_EVENT_RECORD at offset four on both architectures.
type consoleInputRecord struct {
	kind                         uint16
	padding                      uint16
	down                         int32
	repeat, key, scan, character uint16
	control                      uint32
}

func consoleRecord(proc *windows.LazyProc, handle windows.Handle, event *consoleInputRecord, count *uint32) error {
	ok, _, err := proc.Call(uintptr(handle), uintptr(unsafe.Pointer(event)), 1, uintptr(unsafe.Pointer(count)))
	if ok == 0 {
		return err
	}
	return nil
}

// readConsoleKey waits for the next pressed key. No goroutine or blocking
// console read survives cancellation. The prompt owns stdin; concurrent readers
// on the same console are unsupported.
func readConsoleKey(ctx context.Context, handle windows.Handle) (consoleInputRecord, error) {
	for {
		var event consoleInputRecord
		if err := ctx.Err(); err != nil {
			return event, err
		}
		var count uint32
		if err := consoleRecord(peekConsoleInput, handle, &event, &count); err != nil {
			return event, err
		}
		if count == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if err := consoleRecord(readConsoleInput, handle, &event, &count); err != nil {
			return event, err
		}
		if count > 0 && event.kind == 1 && event.down != 0 {
			return event, nil
		}
	}
}

// ReadLine shows prompt and reads one visible line of at most limit UTF-16
// units. It draws the typed characters itself.
func ReadLine(ctx context.Context, in *os.File, out io.Writer, prompt string, limit int) (value string, result error) {
	handle := windows.Handle(in.Fd())
	var previous uint32
	if windows.GetConsoleMode(handle, &previous) != nil {
		return "", ErrUnavailable
	}
	visible := (previous | windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_EXTENDED_FLAGS) &^ (windows.ENABLE_PROCESSED_INPUT | windows.ENABLE_QUICK_EDIT_MODE)
	if windows.SetConsoleMode(handle, visible) != nil {
		return "", ErrUnavailable
	}
	defer func() {
		if result != nil {
			_, _, _ = flushConsoleInput.Call(uintptr(handle))
		}
		if windows.SetConsoleMode(handle, previous) != nil {
			value, result = "", ErrUnavailable
		}
	}()
	if _, err := io.WriteString(out, prompt); err != nil {
		return "", ErrWrite
	}
	units := make([]uint16, 0, limit)
	excess := 0
	for {
		event, err := readConsoleKey(ctx, handle)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", ErrUnavailable
		}
		switch event.character {
		case 3:
			return "", ErrInterrupted
		case 4, 26:
			return "", ErrUnavailable
		case 10, 13:
			if _, err := io.WriteString(out, "\n"); err != nil {
				return "", ErrUnavailable
			}
			if excess > 0 {
				return "", ErrTooLong
			}
			return string(utf16.Decode(units)), nil
		case 8:
			for n := uint16(0); n < event.repeat && (excess > 0 || len(units) > 0); n++ {
				if excess > 0 {
					excess--
				} else {
					units = units[:len(units)-1]
				}
				_, _ = io.WriteString(out, "\b \b")
			}
		case 0:
		default:
			for n := uint16(0); n < event.repeat; n++ {
				if len(units) < limit {
					units = append(units, event.character)
				} else {
					excess++
				}
				// Render control characters as a visible
				// replacement while retaining them for validation.
				shown := event.character
				if shown < 32 || shown == 127 {
					shown = 0xfffd
				}
				if _, err := io.WriteString(out, string(rune(shown))); err != nil {
					return "", ErrUnavailable
				}
			}
		}
	}
}

// ReadSecret shows prompt and reads one line without echo. The caller owns the
// returned bytes and clears them.
func ReadSecret(ctx context.Context, in *os.File, out io.Writer, prompt string, limit int) (value []byte, result error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	handle := windows.Handle(in.Fd())
	var previous uint32
	if windows.GetConsoleMode(handle, &previous) != nil {
		return nil, ErrUnavailable
	}
	quiet := previous &^ (windows.ENABLE_ECHO_INPUT | windows.ENABLE_LINE_INPUT | windows.ENABLE_PROCESSED_INPUT | windows.ENABLE_QUICK_EDIT_MODE)
	quiet |= windows.ENABLE_EXTENDED_FLAGS
	if windows.SetConsoleMode(handle, quiet) != nil {
		return nil, &SetupError{"disable terminal echo"}
	}
	defer func() {
		if result != nil {
			_, _, _ = flushConsoleInput.Call(uintptr(handle))
		}
		if windows.SetConsoleMode(handle, previous) != nil {
			clear(value)
			value, result = nil, ErrRead
		}
	}()
	if out != nil {
		if _, err := io.WriteString(out, prompt); err != nil {
			return nil, ErrWrite
		}
		defer func() { _, _ = io.WriteString(out, "\n") }()
	}
	units := make([]uint16, 0, limit)
	defer func() { clear(units) }()
	for {
		event, err := readConsoleKey(ctx, handle)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrRead
		}
		switch event.character {
		case 3:
			return nil, ErrInterrupted
		case 26:
			return nil, ErrRead
		case 13, 10:
			// utf16.Decode replaces unpaired surrogates; reject them explicitly instead.
			for i := 0; i < len(units); i++ {
				if units[i] >= 0xd800 && units[i] <= 0xdbff {
					if i+1 == len(units) || units[i+1] < 0xdc00 || units[i+1] > 0xdfff {
						return nil, ErrRead
					}
					i++
				} else if units[i] >= 0xdc00 && units[i] <= 0xdfff {
					return nil, ErrRead
				}
			}
			return []byte(string(utf16.Decode(units))), nil
		case 8:
			for n := uint16(0); n < event.repeat && len(units) > 0; n++ {
				last := units[len(units)-1]
				units[len(units)-1] = 0
				units = units[:len(units)-1]
				if last >= 0xdc00 && last <= 0xdfff && len(units) > 0 && units[len(units)-1] >= 0xd800 && units[len(units)-1] <= 0xdbff {
					units[len(units)-1] = 0
					units = units[:len(units)-1]
				}
			}
		case 0:
		default:
			if len(units)+int(event.repeat) > limit {
				return nil, ErrTooLong
			}
			for n := uint16(0); n < event.repeat; n++ {
				units = append(units, event.character)
			}
		}
	}
}
