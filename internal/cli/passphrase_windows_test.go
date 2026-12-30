package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWindowsPassphrasePipeAndCancellation(t *testing.T) {
	value, e := readPassphraseReader(context.Background(), strings.NewReader("한글 secret\r\n"))
	if e != nil || value != "한글 secret" {
		t.Fatal("pipe normalization failed")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	value, e = readPassphraseReader(ctx, r)
	if e == nil || e.Code != "canceled" || value != "" || time.Since(start) > time.Second {
		t.Fatal("blocked pipe cancellation")
	}
	if _, err = r.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
		t.Fatal("canceled input handle remains open")
	}
	if _, e = readTerminalPassphrase(context.Background(), IO{In: strings.NewReader("secret")}, "Prompt"); e == nil || e.Code != "passphrase_required" {
		t.Fatal("redirected stdin prompted")
	}
}
