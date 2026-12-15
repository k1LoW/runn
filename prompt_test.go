package runn

import (
	"os"
	"testing"

	"github.com/Songmu/prompter"
)

func TestPromptOrDefaultReturnsDefaultOnEOF(t *testing.T) {
	t.Setenv("GO_PROMPTER_USE_PIPE", "1")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() {
		os.Stdin = stdin
		_ = r.Close()
	})

	got := promptOrDefault(&prompter.Prompter{Message: "Your name", Default: "guest"})
	if want := "guest"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
