package main

import (
	"context"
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
