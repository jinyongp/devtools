package cliui

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jinyongp/devtools/internal/progress"
)

func TestProgressRestoresEnclosingActivityAndClearsBeforeResult(t *testing.T) {
	var out bytes.Buffer
	p := NewProgress(&out, ProgressOptions{Animate: true, Width: 110})
	ctx := progress.WithObserver(context.Background(), p.Observe)
	finish := progress.Begin(ctx, "Upgrading storage")
	finishWait := progress.Begin(ctx, "Waiting for storage access\n\x1b[2J")
	p.render(p.started.Add(2 * time.Second))
	finishWait()
	p.render(p.started.Add(3 * time.Second))
	finish()
	p.Close()
	p.Close()
	output := out.String()
	plain := strings.NewReplacer("\x1b[2m", "", "\x1b[0m", "").Replace(output)
	if !strings.Contains(plain, "Waiting for storage access\\n\\u001b[2J") || !strings.Contains(plain, "Upgrading storage (3s elapsed)") || !strings.HasSuffix(output, clearProgressLine+showCursor) || strings.Contains(output, "\x1b[2J") {
		t.Fatalf("unsafe or unrestored progress: %q", output)
	}
	if strings.Count(output, hideCursor) != 1 || strings.Count(output, showCursor) != 1 {
		t.Fatalf("cursor visibility changed between frames: %q", output)
	}
}

func TestPlainProgressThrottlesHeartbeatsWithoutTerminalControls(t *testing.T) {
	var out bytes.Buffer
	p := NewProgress(&out, ProgressOptions{})
	finish := progress.Begin(progress.WithObserver(context.Background(), p.Observe), "Waiting for another storage upgrade")
	now := time.Now().Add(2 * time.Second)
	p.render(now)
	p.render(now.Add(time.Second))
	p.render(now.Add(11 * time.Second))
	finish()
	p.Close()
	output := out.String()
	if strings.Count(output, "Waiting for another storage upgrade") != 2 || strings.ContainsAny(output, "\r\x1b") || !strings.Contains(output, "(2s elapsed)") {
		t.Fatalf("invalid plain progress: %q", output)
	}
}

func TestProgressFitsNarrowTerminalAndKeepsColorOptional(t *testing.T) {
	for _, color := range []bool{false, true} {
		var out bytes.Buffer
		p := NewProgress(&out, ProgressOptions{Animate: true, Color: color, Width: 14})
		finish := progress.Begin(progress.WithObserver(context.Background(), p.Observe), "저장소 액세스 기다리는 중")
		p.render(p.started.Add(2 * time.Second))
		p.render(p.started.Add(3 * time.Second))
		finish()
		p.Close()
		output := out.String()
		if strings.Contains(output, "\x1b[36m") != color {
			t.Fatalf("incorrect color policy: %q", output)
		}
		plain := strings.NewReplacer("\x1b[36m", "", "\x1b[0m", "", hideCursor, "", showCursor, "").Replace(output)
		frames := strings.Split(plain, "\r\x1b[2K")
		if len(frames) != 4 || frames[1] == frames[2] || !strings.HasSuffix(frames[1], "…") || cellWidth(frames[1]) >= 14 || cellWidth(frames[2]) >= 14 {
			t.Fatalf("invalid progress frames: %q", frames)
		}
	}
}

func TestProgressSuspendsOverlappingPromptsAndResumesAfterOutput(t *testing.T) {
	for _, animate := range []bool{false, true} {
		var out bytes.Buffer
		p := NewProgress(&out, ProgressOptions{Animate: animate})
		ctx := progress.WithObserver(context.Background(), p.Observe)
		finish := progress.Begin(ctx, "Preparing execution")
		p.render(time.Now().Add(time.Second))
		resume := progress.Suspend(ctx)
		if animate && !strings.HasSuffix(out.String(), clearProgressLine+showCursor) {
			t.Fatalf("prompt would overwrite feedback: %q", out.String())
		}
		other := progress.Suspend(ctx)
		nested := progress.Begin(ctx, "Checking preparation")
		before := out.Len()
		resume()
		p.render(time.Now().Add(3 * time.Second))
		if out.Len() != before {
			t.Fatalf("one prompt resumed another: %q", out.String())
		}
		other()
		p.render(time.Now())
		if out.Len() != before {
			t.Fatal("feedback flashed immediately after native output")
		}
		p.render(time.Now().Add(4 * time.Second))
		nested()
		finish()
		p.Close()
		if !strings.Contains(out.String(), "Checking preparation") {
			t.Fatalf("feedback did not resume: %q", out.String())
		}
		if animate && (strings.Count(out.String(), hideCursor) != 2 || strings.Count(out.String(), showCursor) != 2) {
			t.Fatalf("progress did not restore the cursor for each suspension: %q", out.String())
		}
	}
}

func TestProgressShowsCursorAfterAShortFrameWrite(t *testing.T) {
	var out progressShortWriter
	p := NewProgress(&out, ProgressOptions{Animate: true})
	finish := progress.Begin(progress.WithObserver(context.Background(), p.Observe), "Waiting for storage access")
	p.render(p.started.Add(time.Second))
	finish()
	p.Close()
	if output := out.String(); output != hideCursor+clearProgressLine+showCursor {
		t.Fatalf("cursor stayed hidden after a partial write: %q", output)
	}
}

type progressShortWriter struct{ bytes.Buffer }

func (w *progressShortWriter) WriteString(value string) (int, error) {
	if w.Len() != 0 {
		return w.Buffer.WriteString(value)
	}
	n, _ := w.Buffer.WriteString(value[:len(hideCursor)])
	return n, io.ErrShortWrite
}
