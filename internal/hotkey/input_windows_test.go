package hotkey

import (
	"testing"

	"golang.org/x/sys/windows"
)

func TestWinErrPreservesLastError(t *testing.T) {
	if err := winErr(setWinEventHook, windows.ERROR_ACCESS_DENIED); err != windows.ERROR_ACCESS_DENIED {
		t.Fatalf("lost last error: %v", err)
	}
	for _, last := range []error{nil, windows.ERROR_SUCCESS} {
		if err := winErr(unhookWinEvent, last); err == nil || err.Error() != "UnhookWinEvent failed" {
			t.Fatalf("failure without last error: %v", err)
		}
	}
}
