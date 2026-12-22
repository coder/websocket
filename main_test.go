package websocket_test

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"
)

func goroutineStacks() []byte {
	buf := make([]byte, 512)
	for {
		m := runtime.Stack(buf, true)
		if m < len(buf) {
			return buf[:m]
		}
		buf = make([]byte, len(buf)*2)
	}
}

func TestMain(m *testing.M) {
	code := m.Run()
	want := 1
	if runtime.GOOS == "js" {
		want = 2
	}
	// Transport goroutines may still be exiting after their connections close.
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() != want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n != want {
		fmt.Fprintf(os.Stderr, "goroutine leak detected, expected %d but got %d goroutines\n", want, n)
		fmt.Fprintf(os.Stderr, "%s\n", goroutineStacks())
		os.Exit(1)
	}
	os.Exit(code)
}
