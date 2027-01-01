// Package remoterun runs commands on a host. The side here is a client of a
// process there that holds the command and does not depend on the connection.
package remoterun

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jinyongp/devtools/internal/project"
	"github.com/jinyongp/devtools/internal/protocol"
	"github.com/jinyongp/devtools/internal/terminal"
	"github.com/jinyongp/devtools/internal/values"
)

// messageVersion is the number of the messages between a sender and the process
// that holds a command. That process can come from an older devtools.
const messageVersion = 1

// silence is how long a host waits for a sign of the other side before it gives
// the folder free. ssh looks for a silent host itself.
var silence = 30 * time.Second

// Folder is the copy of one folder on a host. Its name is the last part of the
// path that commands see.
type Folder struct{ ID, Name string }

// The streams of a connection, and of the socket of a command.
const (
	filesStream = "files"
	gitStream   = "git"
	runStream   = "run"
	// withdrawStream stops a new command that did not start yet.
	withdrawStream = "withdraw"
	// stopStream ends a command and drops its result, and forgetStream drops the
	// result of one that ended.
	stopStream   = "stop"
	forgetStream = "forget"
	// valuesStream asks for values from a command there, and pathStream for the
	// search path that a login gives.
	valuesStream = "values"
	pathStream   = "path"
	// inspectStream asks what a command would find on the host.
	inspectStream = "inspect"
)

// opening is first in each stream.
type opening struct {
	Kind   string
	Folder Folder
	// Exchange numbers the exchange that a stream of files or Git belongs to. A
	// new command waits for it before it starts.
	Exchange int
	// Run is the command that the stream or the exchange is for, and New starts it.
	Run string
	New bool
	// Token proves that a request for values comes from the command.
	Token string
	// Received are earlier commands whose results arrived.
	Received []string
}

const openingLimit = 64 << 10

func writeOpening(out io.Writer, o opening) error {
	body, err := json.Marshal(o)
	if err != nil {
		return err
	}
	_, err = out.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
	return err
}

// readOpening reads no further than the opening, because the rest belongs to
// something else.
func readOpening(in io.Reader) (o opening, err error) {
	size := [4]byte{}
	if _, err := io.ReadFull(in, size[:]); err != nil {
		return o, err
	}
	length := binary.BigEndian.Uint32(size[:])
	if length > openingLimit {
		return o, errors.New("the stream starts with something else")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(in, body); err != nil {
		return o, err
	}
	return o, json.Unmarshal(body, &o)
}

// order is a message to the process that holds a command.
type order struct {
	Start  *start
	Attach *attach
	// Input is typed or piped input. InputEnd tells that no more follows.
	Input    *piece
	InputEnd bool
	// Closed are the places where nobody reads the output any more.
	Closed []uint8
	Signal string
	Size   *terminal.Size
	// Resume continues a command after this Ctrl-Z, counted from 1.
	Resume int
	// Seen is how much output is here.
	Seen int64
	// Values answers a request.
	Values *valuesAnswer
	// Received ends the run. Its output and files are here.
	Received bool
}

// stopped answers a request to stop a command.
type stopped struct {
	Where   standing
	Failure *failure
}

// attach continues with the output after an offset.
type attach struct{ Seen int64 }

// Value is a value of the profile that the command gets as a variable.
type Value struct {
	Name, Value string
	Secret      bool
}

// start describes the command.
type start struct {
	// Name is how messages call the command, "" for a program without one.
	Name      string
	Arguments []string
	// Directory is a path in the folder.
	Directory string
	// Umask decides the permissions of files that the command creates.
	Umask int
	// Environment comes from the shell here, where the folder has the paths Roots.
	Environment []Variable
	Roots       []string
	Values      []Value
	// IsolatedRoot is where devtools here has its storage, "" for the usual place.
	IsolatedRoot string
	// Outputs are paths that come back when they are ignored.
	Outputs []string
	// Input, Output and Errors tell which of the three are a terminal here.
	Input, Output, Errors bool
	// Joined is set when both kinds of output go to the same place here. They
	// share one there as well, which keeps their order.
	Joined       bool
	Size         terminal.Size
	Modes        []terminal.Mode
	Requirements requirements
}

// requirements are checked there before the command starts.
type requirements struct {
	Profile, Env string
	Tools        map[string]project.Tool
	// Offset is where the program is in the arguments of devtools.
	Offset *int
}

// The places that output goes to. A terminal shows both kinds of output and
// what is typed.
const (
	toTerminal uint8 = iota
	toOutput
	toErrors
)

type piece struct {
	// To is one of the places for output.
	To   uint8
	At   int64
	Data []byte
}

// report is a message from the process that holds a command.
type report struct {
	Hello  *hello
	Output *piece
	// Gone tells that no process holds the command any more.
	Gone *gone
	// Lost is how much output there is no room for while nobody reads it.
	Lost int64
	// Started tells that the command runs, or ran already.
	Started *started
	// Refused tells why it did not start.
	Refused *refusal
	// Taken is how much input the command read.
	Taken int64
	// Suspended counts how often Ctrl-Z stopped the command.
	Suspended int
	Ended     *outcome
	Values    *valuesRequest
}

type hello struct {
	Version int
	// Received is how much input arrived, and Signals how many signals.
	Received int64
	Signals  int
	// Running is set while there is no result.
	Running bool
	// Input, Output and Errors tell which of the three are a terminal there.
	Input, Output, Errors bool
	// Secrets are the values that must not appear in the output. The process that
	// follows the command now can be another one than before.
	Secrets []string
}

// gone is what is left of a command that did not end by itself. Without Started,
// it did not start and never will.
type gone struct{ Started bool }

type started struct {
	// Left are variables that name something which exists only here.
	Left []string
}

type refusal struct {
	// Checks is the JSON text of the requirements when one of them failed.
	Checks  []byte
	Failure *failure
}

// outcome is how a command ended.
type outcome struct {
	Code    int
	Failure *failure
}

// ValuesRequest asks for the values of a profile.
type ValuesRequest struct {
	Profile, Env, Selection string
	// Inject tells that a command gets the values, which needs the secret ones.
	Inject bool
}

type valuesRequest struct {
	ID int
	ValuesRequest
}

type valuesAnswer struct {
	ID       int
	Snapshot *values.Portable
	Failure  *failure
}

// secrets are the values that the output can have because of an answer.
func (a *valuesAnswer) secrets() []string {
	list := []string{}
	if a.Snapshot != nil {
		for _, e := range a.Snapshot.Entries {
			if e.Kind == values.Secret {
				list = append(list, e.Value)
			}
		}
	}
	return list
}

// failure carries an error of devtools.
type failure struct {
	Code, Message string
	ExitCode      int
	// Details is JSON text.
	Details []byte
}

func failureOf(err *protocol.Error) *failure {
	if err == nil {
		return nil
	}
	details, problem := json.Marshal(err.Details)
	if problem != nil {
		details = nil
	}
	return &failure{Code: err.Code, Message: err.Message, ExitCode: err.ExitCode, Details: details}
}

func (f *failure) error() *protocol.Error {
	if f == nil {
		return nil
	}
	err := protocol.NewError(f.Code, f.Message, f.ExitCode, nil)
	_ = json.Unmarshal(f.Details, &err.Details)
	return err
}
