package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

const desktopDispatcherEnv = "YTMGO_TEST_DESKTOP_DISPATCHER"

// Controller completions use MyGo's main-thread dispatcher. Run it in a
// disposable AppKit process and let Tester render entirely in memory.
func runDesktopDispatcher(m *testing.M, directory string) int {
	log.SetOutput(io.Discard)
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyProhibited)
	mygo.App.SetName("ytmGO Desktop Test")
	mygo.App.SetLocale("en")
	for _, kind := range []mygo.PathName{mygo.PathUserData, mygo.PathCache, mygo.PathLogs} {
		mygo.App.SetPath(kind, filepath.Join(directory, string(kind)))
	}
	code := 1
	mygo.App.WhenReady(func() {
		go func() {
			result := m.Run()
			mygo.RunOnMain(func() {
				code = result
				mygo.App.Quit()
			})
		}()
	})
	if err := mygo.App.Run(); err != nil {
		fmt.Println("desktop fixture could not start AppKit")
		return 1
	}
	return code
}

func withDesktopDispatcher(t *testing.T, timeout time.Duration, test func(*testing.T, string)) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the headless MyGo dispatcher fixture uses AppKit")
	}
	dir := os.Getenv(desktopDispatcherEnv)
	if dir == "" {
		dir = t.TempDir()
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		child := exec.CommandContext(ctx, executable, "-test.run=^"+t.Name()+"$", "-test.v")
		child.Env = []string{desktopDispatcherEnv + "=" + dir, "HOME=" + dir, "CFFIXED_USER_HOME=" + dir, "TMPDIR=" + dir, "LANG=en_US.UTF-8"}
		var report bytes.Buffer
		child.Stdout = &report
		err = child.Run()
		// Report only the fixture assertions, not native framework diagnostics.
		for line := range strings.SplitSeq(report.String(), "\n") {
			if strings.Contains(line, "_test.go:") {
				t.Log(strings.TrimSpace(line))
			}
		}
		if err != nil {
			t.Fatalf("isolated desktop test: %v (deadline: %v)", err, ctx.Err())
		}
		return
	}
	test(t, dir)
}
