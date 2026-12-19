package errutil

import (
	"context"
	"errors"
	"testing"
)

func TestJoinAndFilter(t *testing.T) {
	first, second := errors.New("playback"), errors.New("cleanup")
	if Join(nil, nil) != nil || Join(nil, first, nil) != first {
		t.Fatal("successful cleanup changed the original result")
	}
	mixed := Join(first, nil, errors.Join(context.Canceled, second))
	got := Without(mixed, context.Canceled)
	if !errors.Is(got, first) || !errors.Is(got, second) || errors.Is(got, context.Canceled) {
		t.Fatalf("unexpected remaining failures: %v", got)
	}
	if !errors.Is(mixed, context.Canceled) {
		t.Fatal("filter mutated the original error")
	}
}
