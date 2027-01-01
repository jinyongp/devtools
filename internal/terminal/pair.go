package terminal

// Size is the size of a terminal in characters, and in pixels when it is known.
type Size struct{ Rows, Columns, Width, Height uint16 }

// Mode is one setting of a terminal. The numbers are those of SSH (RFC 4254,
// section 8), so both systems can have other values for them.
type Mode struct {
	Number uint8
	Value  uint32
}

// ProcessOutput is the mode in which a terminal changes the output of programs,
// as it does for the end of a line.
const ProcessOutput = 70
