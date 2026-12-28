package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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

func TestClearCacheOnlyOnItsOwn(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", base)
	dir := filepath.Join(base, "mailsql")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "demo@example.db")
	if err := os.WriteFile(file, []byte("not a database, so clearing deletes it"), 0o600); err != nil {
		t.Fatal(err)
	}
	clear := func(args ...string) (string, error) {
		var out strings.Builder
		err := run(context.Background(), append([]string{"--clear-cache"}, args...), strings.NewReader(""), &out, io.Discard)
		return out.String(), err
	}
	for _, args := range [][]string{{"SELEC 1"}, {"SELECT 1"}, {"EXPLAIN SELECT 1 FROM mail"}, {"--demo"},
		{"--demo", "SELECT 1"}, {"--no-cache"}} {
		if out, err := clear(args...); err == nil || out != "" {
			t.Errorf("%q: got %q, %v", args, out, err)
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("%q touched the cache: %v", args, err)
		}
	}
	for range 2 { // the second time there is nothing to clear
		if out, err := clear(); err != nil || out != "Cleared the mail cache.\n" {
			t.Errorf("got %q, %v", out, err)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("not cleared: %v", err)
		}
	}
}
