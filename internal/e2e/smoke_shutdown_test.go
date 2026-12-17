//go:build smoke

package e2e

import (
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestReleaseSmokeGracefulShutdownOnSIGTERM: container runtimes, Kubernetes and
// systemd stop a process with SIGTERM. It must run the same graceful shutdown
// as Ctrl-C (drain connections, wait for background work, close storage),
// not die on the spot: an abrupt exit drops in-flight emails and webhooks and
// leaves storage-held leases (the identifier migration lock) behind.
func TestReleaseSmokeGracefulShutdownOnSIGTERM(t *testing.T) {
	bin := buildBinary(t)
	httpPort := freePort(t)
	cmd := exec.Command(bin,
		"--database-type=sqlite", "--database-url="+filepath.Join(t.TempDir(), "smoke.db"),
		"--jwt-type=HS256", "--jwt-secret="+smokeJWTSecret,
		"--admin-secret="+smokeAdminSecret,
		"--client-id="+smokeClientID, "--client-secret="+smokeClientSecret,
		fmt.Sprintf("--http-port=%d", httpPort),
		fmt.Sprintf("--metrics-port=%d", freePort(t)),
		fmt.Sprintf("--grpc-port=%d", freePort(t)),
		"--grpc-insecure",
		fmt.Sprintf("--url=http://127.0.0.1:%d", httpPort),
	)
	cmd.Dir = repoRoot(t)
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	healthz := fmt.Sprintf("http://127.0.0.1:%d/healthz", httpPort)
	up := false
	for i := 0; i < 120 && !up; i++ {
		if resp, err := http.Get(healthz); err == nil {
			_ = resp.Body.Close()
			up = resp.StatusCode == http.StatusOK
		}
		if !up {
			time.Sleep(250 * time.Millisecond)
		}
	}
	require.True(t, up, "server never became healthy; output:\n%s", out.String())

	require.NoError(t, cmd.Process.Signal(syscall.SIGTERM))
	select {
	case err := <-done:
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			require.False(t, exitErr.ProcessState.Sys().(syscall.WaitStatus).Signaled(),
				"SIGTERM killed the process instead of starting a graceful shutdown; output:\n%s", out.String())
		}
		require.Contains(t, out.String(), "Signal received, shutting down", "graceful shutdown did not run")
	case <-time.After(60 * time.Second):
		t.Fatalf("server did not exit within 60s of SIGTERM; output:\n%s", out.String())
	}
}
