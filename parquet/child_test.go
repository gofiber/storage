package parquet

import (
	"io"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
)

// children are run by the test binary itself, in a process of their own.
var children = map[string]func(){}

func TestMain(m *testing.M) {
	if name := os.Getenv("PARQUET_CHILD"); name != "" {
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin) // until the test process has ended, however that happens
			os.Exit(3)                           // not 2, as after a panic, and not 66, as after a data race
		}()
		children[name]() // panics for a name that nobody has added; the tests would only start the same child again
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func child(t *testing.T, name string, env ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0])
	_, err := cmd.StdinPipe() // nothing is ever written to it, see TestMain
	require.NoError(t, err)
	// A data race has to end the child at once, because one that is killed later has no exit code to report it.
	cmd.Env = append(append(os.Environ(), "PARQUET_CHILD="+name, "GORACE=halt_on_error=1"), env...)
	cmd.Stderr = os.Stderr
	return cmd
}
