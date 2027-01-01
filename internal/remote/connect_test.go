package remote

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
)

const sender = "0123456789abcdef"

// connect returns what the user would see while it runs.
func connect(t *testing.T, client *Client) []string {
	t.Helper()
	messages, err := try(client)
	if err != nil {
		t.Fatalf("%v (%T)", err, err)
	}
	return messages
}

func try(client *Client) ([]string, error) {
	var mu sync.Mutex
	messages := []string{}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ctx = progress.WithObserver(ctx, func(event progress.Event) {
		mu.Lock()
		defer mu.Unlock()
		if !event.Finished {
			messages = append(messages, event.Message)
		}
	})
	session, err := client.Connect(ctx)
	if err != nil {
		return messages, err
	}
	if session.Hello.OS != runtime.GOOS || session.Hello.Arch != runtime.GOARCH {
		err = fmt.Errorf("unexpected %+v", session.Hello)
	}
	session.Close()
	return messages, err
}

// stored lists the files of devtools on the host.
func stored(t *testing.T, home string) []string {
	t.Helper()
	result := []string{}
	err := filepath.WalkDir(filepath.Join(home, Home), func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			// The host removes an earlier build just now.
			return nil
		}
		if err == nil && !entry.IsDir() {
			name, _ := filepath.Rel(filepath.Join(home, Home), path)
			result = append(result, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

const sending = "Sending devtools to builder"
