package windows

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"

	"github.com/lxc/distrobuilder/v3/shared"
)

const interleavedScript = "for i in $(seq 200); do echo out$i; echo err$i >&2; done"

// requireInterleaved checks that buf holds all of interleavedScript's stdout and stderr lines.
func requireInterleaved(t *testing.T, buf *bytes.Buffer) {
	t.Helper()

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.Len(t, lines, 400)
	for i := 1; i <= 200; i++ {
		require.Contains(t, lines, fmt.Sprintf("out%d", i))
		require.Contains(t, lines, fmt.Sprintf("err%d", i))
	}
}

func TestCommandOutputMergesStreams(t *testing.T) {
	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())

	var out bytes.Buffer
	r.SetOutput(&out, &out)

	ctx, stdout := r.commandOutput(r.ctx, nil, nil)
	err := shared.RunCommand(ctx, nil, stdout, "sh", "-c", interleavedScript)
	require.NoError(t, err)
	requireInterleaved(t, &out)
}

func TestCommandOutputCapturesAndMerges(t *testing.T) {
	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())

	var out, captured bytes.Buffer
	r.SetOutput(&out, &out)

	ctx, stdout := r.commandOutput(r.ctx, &captured, &captured)
	err := shared.RunCommand(ctx, nil, stdout, "sh", "-c", interleavedScript)
	require.NoError(t, err)
	requireInterleaved(t, &captured)
	requireInterleaved(t, &out)
}

func TestCommandOutputCapturesStdoutOnly(t *testing.T) {
	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())

	var out, captured bytes.Buffer
	r.SetOutput(&out, &out)

	ctx, stdout := r.commandOutput(r.ctx, &captured, nil)
	err := shared.RunCommand(ctx, nil, stdout, "sh", "-c", "echo parsed; echo warning >&2")
	require.NoError(t, err)
	require.Equal(t, "parsed\n", captured.String())
	require.Contains(t, out.String(), "parsed\n")
	require.Contains(t, out.String(), "warning\n")
}

func TestCommandOutputSeparateWriters(t *testing.T) {
	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())

	var stdoutBuf, stderrBuf bytes.Buffer
	r.SetOutput(&stdoutBuf, &stderrBuf)

	ctx, stdout := r.commandOutput(r.ctx, nil, nil)
	err := shared.RunCommand(ctx, nil, stdout, "sh", "-c", "echo out; echo err >&2")
	require.NoError(t, err)
	require.Equal(t, "out\n", stdoutBuf.String())
	require.Equal(t, "err\n", stderrBuf.String())
}

func TestCommandOutputDefaults(t *testing.T) {
	r := NewRepackUtil(t.TempDir(), context.Background(), logrus.New())

	// Without configured writers or captures, commands keep the process's own stdout and stderr.
	ctx, stdout := r.commandOutput(r.ctx, nil, nil)
	require.Nil(t, stdout)
	require.Nil(t, ctx.Value(shared.ContextKeyStderr))
}

func TestTeeWriter(t *testing.T) {
	var a, b bytes.Buffer

	require.Nil(t, teeWriter(nil, nil))
	require.Equal(t, &a, teeWriter(&a, nil))
	require.Equal(t, &b, teeWriter(nil, &b))

	_, err := teeWriter(&a, &b).Write([]byte("x"))
	require.NoError(t, err)
	require.Equal(t, "x", a.String())
	require.Equal(t, "x", b.String())
}
