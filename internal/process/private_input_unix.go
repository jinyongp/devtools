//go:build !windows

package process

import (
	"context"
	"os"
	"strconv"
	"sync"
)

type inheritedKey struct{}

// inheritedFiles are passed to the command from descriptor 3 on.
func inheritedFiles(ctx context.Context) []*os.File {
	files, _ := ctx.Value(inheritedKey{}).([]*os.File)
	return files
}

type servedInputs struct {
	paths   []string
	readers []*os.File
	writers sync.WaitGroup
}

func serveInputs(ctx context.Context, inputs [][]byte) (*servedInputs, context.Context, error) {
	s := &servedInputs{}
	for i, data := range inputs {
		reader, writer, err := os.Pipe()
		if err != nil {
			s.close()
			return nil, nil, err
		}
		s.readers = append(s.readers, reader)
		s.paths = append(s.paths, "/dev/fd/"+strconv.Itoa(3+i))
		s.writers.Go(func() {
			defer writer.Close()
			_, _ = writer.Write(data)
		})
	}
	return s, context.WithValue(ctx, inheritedKey{}, s.readers), nil
}

func (s *servedInputs) close() {
	for _, reader := range s.readers {
		_ = reader.Close()
	}
	s.writers.Wait()
}
