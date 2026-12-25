package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestDeleteAsksFirst(t *testing.T) {
	for answer, moved := range map[string]bool{"": false, "\n": false, "n\n": false, "sure\n": false, "y\n": true, "YES\n": true} {
		var out strings.Builder
		err := run(context.Background(), []string{"--demo", "DELETE FROM mail WHERE sender LIKE '%vlada%'"},
			strings.NewReader(answer), &out, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "Moved 40 messages to Trash."); got != moved {
			t.Errorf("answer %q: moved = %v\n%s", answer, got, out.String())
		}
	}
}

// Ctrl+C at the question must not wait for an answer.
func TestDeleteInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	in, _ := io.Pipe() // never answers
	var out strings.Builder
	err := run(ctx, []string{"--demo", "DELETE FROM mail WHERE sender LIKE '%vlada%'"}, in,
		writer(func(p []byte) (int, error) {
			if strings.Contains(string(p), "[y/N]") {
				cancel()
			}
			return out.Write(p)
		}), io.Discard)
	if !errors.Is(err, context.Canceled) || !strings.Contains(out.String(), "Nothing was moved.") {
		t.Errorf("got %v\n%s", err, out.String())
	}
}

type writer func([]byte) (int, error)

func (w writer) Write(p []byte) (int, error) { return w(p) }
