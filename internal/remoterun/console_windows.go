package remoterun

import (
	"io"

	"github.com/jinyongp/devtools/internal/terminal"
)

// console is the three streams here. devtools for Windows only runs commands for
// other computers, so there is no terminal. The tests use this to send commands
// to the same computer.
type console struct {
	in      io.Reader
	outputs [3]io.Writer
}

func openConsole(in io.Reader, out, diagnostic io.Writer) (*console, error) {
	return &console{in: in, outputs: [3]io.Writer{out, out, diagnostic}}, nil
}

func (c *console) describe(*start)                    {}
func (c *console) hide()                              {}
func (c *console) size() terminal.Size                { return terminal.Size{Columns: 80, Rows: 25} }
func (c *console) target(to uint8) io.Writer          { return c.outputs[to] }
func (c *console) attach(l *local, _ <-chan struct{}) { go l.pass(c.in) }
func (c *console) detach()                            {}
func (c *console) close()                             {}
func (c *console) pause()                             {}
func (c *console) rest()                              {}
func (c *console) goOn()                              {}
func (c *console) adapt(*hello)                       {}

func umask() int { return 0 }
