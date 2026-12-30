package pool

import (
	"context"
	"fmt"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

// The runner cache and tool cache volumes are mounted into the runner
// container at runnerCacheDir and runnerToolDir. Their root ownership can
// differ from what ensureVolume prepared: a volume recreated outside Pitlane,
// a stale ownership memo, or Docker copy-up on a custom runner image can leave
// a root-owned mount. Verify the runner can use the mounts as its own user and
// repair their roots without touching the cached content.
const (
	runnerCacheCheckScript = "test -r " + runnerCacheDir + " && test -w " + runnerCacheDir + " && test -x " + runnerCacheDir +
		" && test -r " + runnerToolDir + " && test -w " + runnerToolDir + " && test -x " + runnerToolDir
	runnerCacheRepairScript = "chown " + runnerUID + " " + runnerCacheDir + " " + runnerToolDir +
		" && chmod u+rwx " + runnerCacheDir + " " + runnerToolDir
)

// runnerCacheMounts returns the runner's cache and tool cache mounts at the
// paths the runner and setup-* actions use.
func runnerCacheMounts(cacheVol, toolVol string) []mount.Mount {
	return []mount.Mount{
		{Type: mount.TypeVolume, Source: toolVol, Target: runnerToolDir},
		{Type: mount.TypeVolume, Source: cacheVol, Target: runnerCacheDir},
	}
}

// runOneShot creates, starts and waits for a short-lived container, then
// removes it. It returns the container exit code or an infrastructure error.
func (p *Pool) runOneShot(ctx context.Context, image, user, script string, mounts []mount.Mount) (int64, error) {
	c, err := p.cli.ContainerCreate(ctx, &container.Config{
		Image: image, User: user, Entrypoint: []string{"sh", "-c", script},
		Labels: map[string]string{LabelManaged: "true", LabelRole: "init"},
	}, &container.HostConfig{Mounts: mounts}, nil, nil, "")
	if err != nil {
		return -1, err
	}
	defer p.Remove(context.WithoutCancel(ctx), c.ID)
	if err := p.cli.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		return -1, err
	}
	return p.waitContainer(ctx, c.ID)
}

// ensureRunnerCaches makes sure the runner cache and tool cache volumes exist,
// are writable by the runner user through the same mounts the runner gets, and
// repairs their root ownership when they are not. Only the mount roots are
// chowned/chmodded; existing cache content is preserved.
func (p *Pool) ensureRunnerCaches(ctx context.Context, cfg Config, cacheVol, toolVol string) error {
	// A stale chowned entry can skip ensureVolume for a volume that was
	// removed or recreated: recreate it labeled before probing, so Docker does
	// not auto-create an unlabeled volume for the probe container.
	for _, v := range []string{cacheVol, toolVol} {
		if err := p.createVolume(ctx, v); err != nil {
			return err
		}
	}
	mounts := runnerCacheMounts(cacheVol, toolVol)
	code, err := p.runOneShot(ctx, cfg.RunnerImage, "runner", runnerCacheCheckScript, mounts)
	if err != nil {
		return fmt.Errorf("verify runner caches: %w", err)
	}
	if code == 0 {
		return nil
	}
	p.log.Warn("runner cache mounts are not writable, repairing their root ownership",
		"cache_volume", cacheVol, "toolcache_volume", toolVol, "exit_code", code)
	code, err = p.runOneShot(ctx, cfg.RunnerImage, "root", runnerCacheRepairScript, mounts)
	if err != nil {
		return fmt.Errorf("repair runner caches: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("repair runner caches: exit code %d", code)
	}
	code, err = p.runOneShot(ctx, cfg.RunnerImage, "runner", runnerCacheCheckScript, mounts)
	if err != nil {
		return fmt.Errorf("verify runner caches after repair: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("runner caches are not writable by the runner user (exit code %d)", code)
	}
	return nil
}
