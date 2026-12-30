package terminal

import (
	"context"
	"os"
	"unicode"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

const (
	virtualKeyUp   = 0x26
	virtualKeyDown = 0x28
)

// Keys reads single keys. Close restores the console.
type Keys struct {
	handle   windows.Handle
	previous uint32
	pending  Key
	repeat   uint16
	high     uint16 // first half of a character that needs two units
}

// OpenKeys turns off echo and line editing. It drops input typed before the
// question, so an earlier Enter cannot answer it.
func OpenKeys(_ context.Context, in *os.File) (*Keys, error) {
	handle := windows.Handle(in.Fd())
	var previous uint32
	if windows.GetConsoleMode(handle, &previous) != nil {
		return nil, ErrUnavailable
	}
	mode := previous&^(windows.ENABLE_ECHO_INPUT|windows.ENABLE_LINE_INPUT|windows.ENABLE_PROCESSED_INPUT|windows.ENABLE_QUICK_EDIT_MODE|windows.ENABLE_VIRTUAL_TERMINAL_INPUT) | windows.ENABLE_EXTENDED_FLAGS
	if windows.SetConsoleMode(handle, mode) != nil {
		return nil, ErrUnavailable
	}
	_, _, _ = flushConsoleInput.Call(uintptr(handle))
	return &Keys{handle: handle, previous: previous}, nil
}

// OpenScreen lets out interpret cursor movement. It reports false when the
// console cannot; otherwise the returned function restores the output mode.
func OpenScreen(out *os.File) (func(), bool) {
	handle := windows.Handle(out.Fd())
	var previous uint32
	if windows.GetConsoleMode(handle, &previous) != nil {
		return nil, false
	}
	mode := previous | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
	if mode == previous {
		return func() {}, true
	}
	if windows.SetConsoleMode(handle, mode) != nil {
		return nil, false
	}
	return func() { _ = windows.SetConsoleMode(handle, previous) }, true
}

func (k *Keys) Close() { _ = windows.SetConsoleMode(k.handle, k.previous) }

// Next waits for the next key and ignores keys without a meaning here.
func (k *Keys) Next(ctx context.Context) (Key, error) {
	for {
		if k.repeat > 0 {
			k.repeat--
			return k.pending, nil
		}
		event, err := readConsoleKey(ctx, k.handle)
		if err != nil {
			if ctx.Err() != nil {
				return Key{}, ctx.Err()
			}
			return Key{}, ErrUnavailable
		}
		key := Key{}
		switch {
		case event.character == 3:
			return Key{}, ErrInterrupted
		case event.key == virtualKeyUp && event.character == 0:
			key.Code = KeyUp
		case event.key == virtualKeyDown && event.character == 0:
			key.Code = KeyDown
		case event.character == 10 || event.character == 13:
			key.Code = KeyEnter
		case event.character == 27:
			key.Code = KeyEscape
		case event.character == 8 || event.character == 127:
			key.Code = KeyBackspace
		case utf16.IsSurrogate(rune(event.character)) && event.character < 0xdc00:
			k.high = event.character
			continue
		default:
			key.Rune = rune(event.character)
			if utf16.IsSurrogate(key.Rune) {
				key.Rune = utf16.DecodeRune(rune(k.high), key.Rune)
			}
			k.high = 0
			if key.Rune == unicode.ReplacementChar || unicode.IsControl(key.Rune) {
				continue
			}
		}
		k.pending, k.repeat = key, max(1, event.repeat)
	}
}
