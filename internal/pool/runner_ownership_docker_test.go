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
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
)

// runnerProbeScript is installed as run.sh in the derived test images. It
// performs real directory creation and writes under both cache roots, mirrors
// the jsonnet toolcache mkdir path from the native-runner failures, and
// checks a marker left in the tool cache when present.
const runnerProbeScript = `#!/bin/bash
set -e
for d in /home/runner/.cache /opt/hostedtoolcache; do
	test -r "$d" && test -w "$d" && test -x "$d"
	mkdir -p "$d/pitlane-probe"
	echo ok > "$d/pitlane-probe/write"
	rm -rf "$d/pitlane-probe"
done
mkdir -p /opt/hostedtoolcache/jsonnet
echo ok > /opt/hostedtoolcache/jsonnet/marker
if [ -e /opt/hostedtoolcache/pitlane-keep ]; then
	test "$(cat /opt/hostedtoolcache/pitlane-keep)" = keep
fi
echo runner-cache-ok
`

// setupPythonScript runs the actual actions/python-versions setup.sh from the
// same release URL that failed in the native-runner incident, after creating
// the jsonnet toolcache directory.
const setupPythonScript = `#!/bin/bash
set -e
work=$(mktemp -d)
curl -fsSL --retry 3 -o "$work/python.tgz" "https://github.com/actions/python-versions/releases/download/3.13.18-40336726450/python-3.13.18-linux-24.04-x64.tar.gz"
tar -xzf "$work/python.tgz" -C "$work"
cd "$work"
bash ./setup.sh
test -f /opt/hostedtoolcache/Python/3.13.18/x64.complete
mkdir -p /opt/hostedtoolcache/jsonnet
echo ok > /home/runner/.cache/pitlane-probe
echo runner-cache-ok
`

// TestRunnerCacheOwnershipRealDocker exercises Pitlane's runner container
// definition against an isolated local Docker daemon. It is opt-in and
// refuses to run when the daemon already has Pitlane-managed resources, so it
// cannot touch a production controller's containers or volumes:
//
//	PITLANE_E2E_DOCKER=1 go test ./internal/pool -run RunnerCacheOwnership -v
//
// Run it against a throwaway Docker daemon (DOCKER_HOST=...).
func TestRunnerCacheOwnershipRealDocker(t *testing.T) {
	if os.Getenv("PITLANE_E2E_DOCKER") == "" {
		t.Skip("set PITLANE_E2E_DOCKER=1 (needs an isolated Docker daemon and network)")
	}
	requireIsolatedDocker(t)
	baseTag := fmt.Sprintf("pitlane-e2e-runner:default-%d", time.Now().UnixNano())
	buildRunnerImage(t, OfficialRunnerImage, baseTag, "", runnerProbeScript)
	noSudoTag := fmt.Sprintf("pitlane-e2e-runner:nosudo-%d", time.Now().UnixNano())
	buildRunnerImage(t, baseTag, noSudoTag, "RUN rm -f /usr/bin/sudo\n", "")
	customTag := fmt.Sprintf("pitlane-e2e-runner:uid-%d", time.Now().UnixNano())
	buildRunnerImage(t, OfficialRunnerImage, customTag, "RUN usermod -u 2001 runner\n", runnerProbeScript)
	setupTag := fmt.Sprintf("pitlane-e2e-runner:setup-python-%d", time.Now().UnixNano())
	buildRunnerImage(t, OfficialRunnerImage, setupTag,
		"RUN apt-get update && apt-get install -y --no-install-recommends tar gzip xz-utils ca-certificates && rm -rf /var/lib/apt/lists/*\n",
		setupPythonScript)

	t.Run("cold and reused volumes", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, baseTag, 1)
		ctx := testContext(t, 2*time.Minute)
		spec := specs[0]
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		requireRunnerOK(t, runRealRunner(ctx, p, spec))
		if !volumeHasFile(t, baseTag, toolVol, "jsonnet/marker") {
			t.Fatal("the jsonnet directory marker was not written")
		}
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, baseTag, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("volume %s root is %q, want uid 1001", v, got)
			}
			vol, err := p.cli.VolumeInspect(ctx, v)
			if err != nil {
				t.Fatal(err)
			}
			if vol.Labels[LabelManaged] != "true" || vol.Labels[LabelVolume] == "" {
				t.Fatalf("volume %s labels %v, want managed identity", v, vol.Labels)
			}
		}
		runInVolume(t, baseTag, toolVol, "printf keep > /v/pitlane-keep")
		requireRunnerOK(t, runRealRunner(ctx, p, spec))
		if !volumeHasFile(t, baseTag, toolVol, "pitlane-keep") {
			t.Fatal("reused volume lost its cached marker")
		}
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, baseTag, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("reused volume %s root is %q, want uid 1001", v, got)
			}
		}
	})

	t.Run("external volume replacement", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, baseTag, 1)
		ctx := testContext(t, 2*time.Minute)
		spec := specs[0]
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		for _, v := range []string{cacheVol, toolVol} {
			if err := p.ensureVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		for _, v := range []string{cacheVol, toolVol} {
			docker(t, "volume", "rm", "-f", v)
			docker(t, "volume", "create", v)
		}
		requireRunnerOK(t, runRealRunner(ctx, p, spec))
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, baseTag, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("volume %s root is %q, want uid 1001", v, got)
			}
		}
	})

	t.Run("root changed after init preserves cache", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, baseTag, 1)
		ctx := testContext(t, 2*time.Minute)
		spec := specs[0]
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		for _, v := range []string{cacheVol, toolVol} {
			if err := p.ensureVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		runInVolume(t, baseTag, toolVol, "printf keep > /v/pitlane-keep")
		docker(t, "run", "--rm", "--user", "0", "--entrypoint", "/bin/bash",
			"-v", cacheVol+":/cache", "-v", toolVol+":/tool", baseTag, "-c",
			"chown 0:0 /cache /tool && chmod 0700 /cache /tool")
		requireRunnerOK(t, runRealRunner(ctx, p, spec))
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, baseTag, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("volume %s root is %q, want uid 1001", v, got)
			}
		}
		if !volumeHasFile(t, baseTag, toolVol, "pitlane-keep") {
			t.Fatal("repair lost cached content")
		}
	})

	t.Run("concurrent cold same-owner runners", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, baseTag, 2)
		ctx := testContext(t, 3*time.Minute)
		results := make([]runnerResult, len(specs))
		var wg sync.WaitGroup
		for i, spec := range specs {
			wg.Add(1)
			go func(i int, spec RunnerSpec) {
				defer wg.Done()
				results[i] = runRealRunner(ctx, p, spec)
			}(i, spec)
		}
		wg.Wait()
		for _, res := range results {
			requireRunnerOK(t, res)
		}
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, specs[0])
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, baseTag, v); !strings.HasPrefix(got, "1001:") {
				t.Fatalf("volume %s root is %q, want uid 1001", v, got)
			}
		}
	})

	t.Run("custom runner UID", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, customTag, 1)
		ctx := testContext(t, 2*time.Minute)
		spec := specs[0]
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		requireRunnerOK(t, runRealRunner(ctx, p, spec))
		for _, v := range []string{cacheVol, toolVol} {
			if got := volumeRootOwner(t, customTag, v); !strings.HasPrefix(got, "2001:") {
				t.Fatalf("volume %s root is %q, want uid 2001", v, got)
			}
		}
	})

	t.Run("setup-python install script", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, setupTag, 1)
		ctx := testContext(t, 6*time.Minute)
		spec := specs[0]
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		for _, v := range []string{cacheVol, toolVol} {
			if err := p.ensureVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		docker(t, "run", "--rm", "--user", "0", "--entrypoint", "/bin/bash",
			"-v", cacheVol+":/cache", "-v", toolVol+":/tool", setupTag, "-c",
			"chown 0:0 /cache /tool && chmod 0700 /cache /tool")
		requireRunnerOK(t, runRealRunner(ctx, p, spec))
		for _, path := range []string{"Python/3.13.18/x64.complete", "jsonnet/marker"} {
			if !volumeHasFile(t, setupTag, toolVol, path) {
				t.Fatalf("setup-python toolcache lacks %s", path)
			}
		}
		if !volumeHasFile(t, setupTag, cacheVol, "pitlane-probe") {
			t.Fatal("setup-python cache write did not happen")
		}
	})

	t.Run("cannot repair without sudo", func(t *testing.T) {
		p, specs := realRunnerPoolSlots(t, noSudoTag, 1)
		ctx := testContext(t, 2*time.Minute)
		spec := specs[0]
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, spec)
		for _, v := range []string{cacheVol, toolVol} {
			if err := p.ensureVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
		docker(t, "run", "--rm", "--user", "0", "--entrypoint", "/bin/bash",
			"-v", cacheVol+":/cache", "-v", toolVol+":/tool", noSudoTag, "-c",
			"chown 0:0 /cache /tool && chmod 0700 /cache /tool")
		res := runRealRunner(ctx, p, spec)
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.code == 0 || strings.Contains(res.logs, "runner-cache-ok") {
			t.Fatalf("runner started despite failed repair: code %d logs %q", res.code, res.logs)
		}
		for _, want := range []string{"cannot repair runner cache mount", runnerToolDir, "uid=", "gid=", "before=uid=0 gid=0 mode=700", "sudo -n chown failed"} {
			if !strings.Contains(res.logs, want) {
				t.Fatalf("failure logs lack %q:\n%s", want, res.logs)
			}
		}
	})
}

// requireIsolatedDocker refuses to run the destructive test against a daemon
// that already has Pitlane-managed containers or volumes.
func requireIsolatedDocker(t *testing.T) {
	t.Helper()
	for _, args := range [][]string{
		{"ps", "-aq", "--filter", "label=" + LabelManaged + "=true"},
		{"volume", "ls", "-q", "--filter", "label=" + LabelManaged + "=true"},
	} {
		out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // G204: fixed test helper command
		if err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if strings.TrimSpace(string(out)) != "" {
			t.Fatalf("refusing to run destructive Docker test: existing Pitlane-managed resources (%s); point DOCKER_HOST at an isolated daemon", strings.TrimSpace(string(out)))
		}
	}
}

func buildRunnerImage(t *testing.T, base, tag, extra, script string) {
	t.Helper()
	dir := t.TempDir()
	dockerfile := "FROM " + base + "\nUSER root\n" + extra
	if script != "" {
		if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: executable test script
			t.Fatal(err)
		}
		dockerfile += "COPY run.sh /home/runner/run.sh\nRUN chmod 0755 /home/runner/run.sh\n"
	}
	dockerfile += "USER runner\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		t.Fatal(err)
	}
	docker(t, "build", "-t", tag, dir)
	t.Cleanup(func() {
		out, err := exec.Command("docker", "rmi", "-f", tag).CombinedOutput() //nolint:gosec // G204: fixed test cleanup
		if err != nil {
			t.Logf("cleanup image %s: %v\n%s", tag, err, out)
		}
	})
}

func realRunnerPoolSlots(t *testing.T, image string, count int) (*Pool, []RunnerSpec) {
	t.Helper()
	p, err := New(Config{Slots: 1, RunnerImage: image, StateFile: filepath.Join(t.TempDir(), "state.json")},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	base := 30000 + int(time.Now().UnixNano()%10000)
	owner := fmt.Sprintf("pitlaneit%d", time.Now().UnixNano())
	specs := make([]RunnerSpec, count)
	for i := range count {
		slot := base + i
		specs[i] = RunnerSpec{Name: fmt.Sprintf("pitlane-e2e-%d-%d", time.Now().UnixNano(), i), JITConfig: "jit",
			TargetID: 1, Owner: owner, Lease: Lease{Slot: slot, Owner: owner, TargetID: 1}}
	}
	var targetIDs []string
	t.Cleanup(func() {
		ctx := context.Background()
		for _, spec := range specs {
			if err := p.cli.ContainerRemove(ctx, spec.Name, container.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
				t.Logf("cleanup runner %s: %v", spec.Name, err)
			}
		}
		for _, id := range targetIDs {
			if err := p.cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) {
				t.Logf("cleanup target %s: %v", id, err)
			}
		}
		cacheVol, toolVol := runnerVolumes(p.Config().CacheScope, specs[0])
		vols := []string{cacheVol, toolVol}
		for _, spec := range specs {
			vols = append(vols, slotWork(spec.Lease.Slot), slotExternals(spec.Lease.Slot))
		}
		for _, v := range vols {
			out, err := exec.Command("docker", "volume", "rm", "-f", v).CombinedOutput() //nolint:gosec // G204: fixed test cleanup
			if err != nil && !strings.Contains(strings.ToLower(string(out)), "no such volume") {
				t.Logf("cleanup volume %s: %v\n%s", v, err, out)
			}
		}
	})
	ctx := context.Background()
	for _, spec := range specs {
		target, err := p.cli.ContainerCreate(ctx, &container.Config{
			Image: image, Entrypoint: []string{"/bin/sleep"}, Cmd: []string{"infinity"},
			Labels: map[string]string{LabelManaged: "true", LabelRole: "e2e-test"},
		}, &container.HostConfig{}, nil, nil, slotName(spec.Lease.Slot))
		if err != nil {
			t.Fatal(err)
		}
		targetIDs = append(targetIDs, target.ID)
		if err := p.cli.ContainerStart(ctx, target.ID, container.StartOptions{}); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{slotWork(spec.Lease.Slot), slotExternals(spec.Lease.Slot)} {
			if err := p.createVolume(ctx, v); err != nil {
				t.Fatal(err)
			}
		}
	}
	return p, specs
}

type runnerResult struct {
	code int64
	logs string
	err  error
}

func runRealRunner(ctx context.Context, p *Pool, spec RunnerSpec) runnerResult {
	id, err := p.StartRunner(ctx, spec)
	if err != nil {
		return runnerResult{err: err}
	}
	defer p.Remove(context.Background(), id)
	code, err := p.waitContainer(ctx, id)
	if err != nil {
		return runnerResult{err: err}
	}
	var logs bytes.Buffer
	if err := p.Logs(context.Background(), id, false, &logs); err != nil {
		return runnerResult{err: err}
	}
	return runnerResult{code: code, logs: logs.String()}
}

func requireRunnerOK(t *testing.T, res runnerResult) {
	t.Helper()
	if res.err != nil {
		t.Fatal(res.err)
	}
	if res.code != 0 || !strings.Contains(res.logs, "runner-cache-ok") {
		t.Fatalf("runner exited %d:\n%s", res.code, res.logs)
	}
}

func testContext(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func volumeRootOwner(t *testing.T, image, vol string) string {
	t.Helper()
	return strings.TrimSpace(docker(t, "run", "--rm", "--user", "0", "--entrypoint", "stat",
		"-v", vol+":/v", image, "-c", "%u:%g %a", "/v"))
}

func runInVolume(t *testing.T, image, vol, script string) {
	t.Helper()
	docker(t, "run", "--rm", "--entrypoint", "/bin/bash", "-v", vol+":/v", image, "-c", script)
}

func volumeHasFile(t *testing.T, image, vol, path string) bool {
	t.Helper()
	cmd := exec.Command("docker", "run", "--rm", "--entrypoint", "/bin/bash", //nolint:gosec // G204: fixed test helper
		"-v", vol+":/v", image, "-c", "test -f /v/"+path)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return true
	}
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false
	}
	t.Fatalf("check %s in %s: %v\n%s", path, vol, err, out)
	return false
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput() //nolint:gosec // G204: test helper
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}
