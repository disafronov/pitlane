package pool

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

// These tests run Pitlane's runner container definition against the local
// Docker daemon. They need Docker and network access:
// PITLANE_E2E_DOCKER=1 go test ./internal/pool -run RunnerCacheOwnership -v
func TestRunnerCacheOwnershipRealDocker(t *testing.T) {
	if os.Getenv("PITLANE_E2E_DOCKER") == "" {
		t.Skip("set PITLANE_E2E_DOCKER=1 (needs Docker and network)")
	}
	baseTag := fmt.Sprintf("pitlane-e2e-runner:default-%d", time.Now().UnixNano())
	buildRunnerImage(t, baseTag, "")
	customTag := fmt.Sprintf("pitlane-e2e-runner:uid-%d", time.Now().UnixNano())
	buildRunnerImage(t, customTag, "RUN usermod -u 2001 runner\n")

	t.Run("external volume replacement", func(t *testing.T) {
		image := baseTag
		p, spec := realRunnerPool(t, image)
		defer cleanupRealRunner(t, p, spec)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		for _, v := range []string{cacheVol, toolVol} {
			if err := p.ensureVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		// Replace the volumes outside Pitlane: the memo still holds the old
		// identities and the new volumes are root-owned and unlabeled.
		for _, v := range []string{cacheVol, toolVol} {
			docker(t, "volume", "rm", "-f", v)
			docker(t, "volume", "create", v)
		}
		time.Sleep(100 * time.Millisecond)
		code, logs := startAndWaitRunner(t, p, ctx, spec)
		if code != 0 || !strings.Contains(logs, "runner-cache-ok") {
			t.Fatalf("runner exited %d:\n%s", code, logs)
		}
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, image, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("volume %s root is %q, want uid 1001", v, got)
			}
		}
	})

	t.Run("root changed after init", func(t *testing.T) {
		image := baseTag
		p, spec := realRunnerPool(t, image)
		defer cleanupRealRunner(t, p, spec)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		for _, v := range []string{cacheVol, toolVol} {
			if err := p.ensureVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		// Same volume identities but their roots are no longer writable by
		// the runner user (for example a job using sudo or Docker copy-up).
		docker(t, "run", "--rm", "--user", "0", "--entrypoint", "/bin/bash",
			"-v", cacheVol+":/cache", "-v", toolVol+":/tool", image, "-c",
			"chown 0:0 /cache /tool && chmod 0700 /cache /tool")
		code, logs := startAndWaitRunner(t, p, ctx, spec)
		if code != 0 || !strings.Contains(logs, "runner-cache-ok") {
			t.Fatalf("runner exited %d:\n%s", code, logs)
		}
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, image, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("volume %s root is %q, want uid 1001", v, got)
			}
		}
	})

	t.Run("custom runner UID", func(t *testing.T) {
		image := customTag
		p, spec := realRunnerPool(t, image)
		defer cleanupRealRunner(t, p, spec)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		code, logs := startAndWaitRunner(t, p, ctx, spec)
		if code != 0 || !strings.Contains(logs, "runner-cache-ok") {
			t.Fatalf("runner exited %d:\n%s", code, logs)
		}
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, image, v); !strings.HasPrefix(got, "2001:") {
				t.Fatalf("volume %s root is %q, want uid 2001", v, got)
			}
		}
	})
}

func buildRunnerImage(t *testing.T, tag, extra string) {
	t.Helper()
	dir := t.TempDir()
	const script = `#!/bin/bash
set -e
for d in /home/runner/.cache /opt/hostedtoolcache; do
	test -r "$d" && test -w "$d" && test -x "$d"
done
echo runner-cache-ok
`
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: executable test script
		t.Fatal(err)
	}
	dockerfile := "FROM " + OfficialRunnerImage + "\nUSER root\n" + extra +
		"COPY run.sh /home/runner/run.sh\nRUN chmod 0755 /home/runner/run.sh\nUSER runner\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	docker(t, "build", "-t", tag, dir)
	t.Cleanup(func() { _ = exec.Command("docker", "rmi", "-f", tag).Run() }) //nolint:gosec // G204: fixed test cleanup
}

func realRunnerPool(t *testing.T, image string) (*Pool, RunnerSpec) {
	t.Helper()
	p, err := New(Config{Slots: 1, RunnerImage: image, StateFile: filepath.Join(t.TempDir(), "state.json")},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	owner := fmt.Sprintf("pitlaneit%d", time.Now().UnixNano())
	slot := 20000 + int(time.Now().UnixNano()%10000)
	spec := RunnerSpec{Name: fmt.Sprintf("pitlane-e2e-%d", time.Now().UnixNano()), JITConfig: "jit", TargetID: 1, Owner: owner, Lease: Lease{Slot: slot, Owner: owner, TargetID: 1}}
	ctx := context.Background()
	target, err := p.cli.ContainerCreate(ctx, &container.Config{Image: image, Entrypoint: []string{"/bin/sleep"}, Cmd: []string{"infinity"}},
		&container.HostConfig{}, nil, nil, slotName(slot))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.cli.ContainerStart(ctx, target.ID, container.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Remove(context.Background(), target.ID) })
	for _, v := range []string{slotWork(slot), slotExternals(slot)} {
		if err := p.createVolume(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	return p, spec
}

func cleanupRealRunner(t *testing.T, p *Pool, spec RunnerSpec) {
	t.Helper()
	ctx := context.Background()
	_ = p.cli.ContainerRemove(ctx, spec.Name, container.RemoveOptions{Force: true})
	cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
	for _, v := range []string{cacheVol, toolVol, slotWork(spec.Lease.Slot), slotExternals(spec.Lease.Slot)} {
		_ = exec.Command("docker", "volume", "rm", "-f", v).Run() //nolint:gosec // G204: fixed test cleanup
	}
}

func startAndWaitRunner(t *testing.T, p *Pool, ctx context.Context, spec RunnerSpec) (int64, string) {
	t.Helper()
	id, err := p.StartRunner(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Remove(context.Background(), id)
	code, err := p.waitContainer(ctx, id)
	if err != nil {
		t.Fatalf("wait for runner: %v", err)
	}
	var logs bytes.Buffer
	if err := p.Logs(context.Background(), id, false, &logs); err != nil {
		t.Fatalf("runner logs: %v", err)
	}
	return code, logs.String()
}

func volumeRootOwner(t *testing.T, image, vol string) string {
	t.Helper()
	return strings.TrimSpace(docker(t, "run", "--rm", "--user", "0", "--entrypoint", "stat",
		"-v", vol+":/v", image, "-c", "%u:%g %a", "/v"))
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // G204: test helper
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
