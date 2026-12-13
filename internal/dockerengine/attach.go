package dockerengine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Attachment is a connection to a container's standard streams. Output is
// the Engine's 8-byte framed stream; Demultiplex splits it.
type Attachment struct {
	conn   net.Conn
	output *bufio.Reader
}

// Attach connects to the container's stdin, stdout and stderr. Output
// written before the call is not replayed. The context bounds the whole
// connection, so a cancelled caller never leaves it open.
func (c *Client) Attach(ctx context.Context, id string) (*Attachment, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	query := url.Values{"stream": {"1"}, "stdin": {"1"}, "stdout": {"1"}, "stderr": {"1"}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://engine/v"+APIVersion+"/containers/"+url.PathEscape(id)+"/attach?"+query.Encode(), nil)
	if err != nil {
		stop()
		_ = conn.Close()
		return nil, err
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "tcp")
	if err := request.Write(conn); err != nil {
		stop()
		_ = conn.Close()
		return nil, err
	}
	output := bufio.NewReader(conn)
	response, err := http.ReadResponse(output, request)
	if err != nil {
		stop()
		_ = conn.Close()
		return nil, err
	}
	if response.StatusCode != http.StatusSwitchingProtocols && response.StatusCode != http.StatusOK {
		defer response.Body.Close()
		var message struct {
			Message string `json:"message"`
		}
		data, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
		if json.Unmarshal(data, &message) != nil || message.Message == "" {
			message.Message = strings.TrimSpace(string(data))
		}
		stop()
		_ = conn.Close()
		return nil, &Error{Status: response.StatusCode, Message: message.Message}
	}
	return &Attachment{conn: conn, output: output}, nil
}

// Write sends bytes to the container's stdin.
func (a *Attachment) Write(p []byte) (int, error) { return a.conn.Write(p) }

// CloseStdin ends the container's stdin; output keeps arriving.
func (a *Attachment) CloseStdin() error {
	if half, ok := a.conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return errors.New("the engine connection cannot end stdin alone")
}

// Output is the framed stdout and stderr of the container.
func (a *Attachment) Output() io.Reader { return a.output }

func (a *Attachment) Close() error { return a.conn.Close() }

// Event is one container event.
type Event struct {
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
}

// Events passes the container events with the given actions and labels to
// fn until ctx ends or the stream breaks.
func (c *Client) Events(ctx context.Context, labels map[string]string, actions []string, fn func(Event)) error {
	filters := map[string][]string{"type": {"container"}, "event": actions}
	for key, value := range labels {
		filters["label"] = append(filters["label"], key+"="+value)
	}
	data, err := json.Marshal(filters)
	if err != nil {
		return err
	}
	response, err := c.request(ctx, http.MethodGet, "/events", url.Values{"filters": {string(data)}}, nil, "")
	if err != nil {
		return err
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	for {
		var event Event
		if err := decoder.Decode(&event); err != nil {
			return err
		}
		fn(event)
	}
}

// Processes lists the command lines of the processes running in a
// container.
func (c *Client) Processes(ctx context.Context, id string) ([]string, error) {
	var top struct {
		Titles    []string   `json:"Titles"`
		Processes [][]string `json:"Processes"`
	}
	if err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/top", nil, nil, &top); err != nil {
		return nil, err
	}
	column := -1
	for i, title := range top.Titles {
		if title == "CMD" || title == "COMMAND" {
			column = i
		}
	}
	if column < 0 {
		return nil, errors.New("the engine lists processes without their command")
	}
	var out []string
	for _, p := range top.Processes {
		if column < len(p) {
			out = append(out, p[column])
		}
	}
	return out, nil
}

// Exec runs cmd in a running container as user, without stdin or a
// terminal, writes its output and returns its exit code.
func (c *Client) Exec(ctx context.Context, id, user string, cmd []string, stdout, stderr io.Writer) (int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	config := map[string]any{"User": user, "Cmd": cmd, "AttachStdout": true, "AttachStderr": true}
	if err := c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/exec", nil, config, &created); err != nil {
		return 0, err
	}
	data, err := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return 0, err
	}
	response, err := c.request(ctx, http.MethodPost, "/exec/"+url.PathEscape(created.ID)+"/start", nil, strings.NewReader(string(data)), "application/json")
	if err != nil {
		return 0, err
	}
	err = Demultiplex(response.Body, stdout, stderr)
	response.Body.Close()
	if err != nil {
		return 0, err
	}
	var state struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
	}
	if err := c.call(ctx, http.MethodGet, "/exec/"+url.PathEscape(created.ID)+"/json", nil, nil, &state); err != nil {
		return 0, err
	}
	if state.Running {
		return 0, errors.New("the command was still running when its output ended")
	}
	return state.ExitCode, nil
}

// CopyFrom returns a tar archive of path inside the container.
func (c *Client) CopyFrom(ctx context.Context, id, path string) (io.ReadCloser, error) {
	response, err := c.request(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/archive", url.Values{"path": {path}}, nil, "")
	if err != nil {
		return nil, err
	}
	return response.Body, nil
}
