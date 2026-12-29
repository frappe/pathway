package patches

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/redis/go-redis/v9"
)

// The control plane is told the patches in the order they are listed, and the one it names is the
// one that runs: its line or its error comes back, and a name not listed is an error.
func TestTheNamedPatchRunsAndNoOther(t *testing.T) {
	shipped := all
	t.Cleanup(func() { all = shipped })
	answers := func(line string, err error) func(context.Context, *redis.Client) (string, error) {
		return func(context.Context, *redis.Client) (string, error) { return line, err }
	}
	gone := errors.New("store gone")
	all = []patch{{"first", answers("first ran", nil)}, {"second", answers("", gone)}}

	if names := Names(); !slices.Equal(names, []string{"first", "second"}) {
		t.Fatalf("Names = %q, want them in listed order", names)
	}
	if line, err := Run(context.Background(), nil, "first"); line != "first ran" || err != nil {
		t.Fatalf("first = %q, %v; want its line", line, err)
	}
	if _, err := Run(context.Background(), nil, "second"); !errors.Is(err, gone) {
		t.Fatalf("second = %v, want its own error", err)
	}
	if _, err := Run(context.Background(), nil, "third"); err == nil {
		t.Fatal("a name not listed ran, want an error")
	}
}
