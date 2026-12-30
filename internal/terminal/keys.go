package terminal

// KeyCode names the keys a list question uses.
type KeyCode int

const (
	KeyRune KeyCode = iota
	KeyUp
	KeyDown
	KeyEnter
	KeyEscape
	KeyBackspace
)

// Key is one pressed key. Rune is set for KeyRune only.
type Key struct {
	Code KeyCode
	Rune rune
}
