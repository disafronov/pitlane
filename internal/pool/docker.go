package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
)

// EnsureImage pulls an image if missing (or always when force is set).
func (p *Pool) EnsureImage(ctx context.Context, ref string, force bool) error {
	if !force {
		if _, err := p.cli.ImageInspect(ctx, ref); err == nil {
			return nil
		}
	}
	p.log.Info("pulling image", "image", ref)
	rc, err := p.cli.ImagePull(ctx, ref, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	defer rc.Close()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	return nil
}

// ensureMirror runs the pull-through Docker Hub mirror when cfg enables it.
func (p *Pool) ensureMirror(ctx context.Context, cfg Config) error {
	if !cfg.Mirror {
		return nil
	}
	if err := p.ensureNetwork(ctx, mirrorNetwork, false); err != nil {
		return err
	}
	if _, err := p.cli.ContainerInspect(ctx, mirrorName); err == nil {
		_ = p.cli.ContainerStart(ctx, mirrorName, container.StartOptions{})
		return nil
	}
	const img = mirrorImage
	if err := p.EnsureImage(ctx, img, false); err != nil {
		return err
	}
	if err := p.ensureVolume(ctx, mirrorVolume); err != nil {
		return err
	}
	_, err := p.cli.ContainerCreate(ctx, &container.Config{
		Image:  img,
		Env:    []string{"REGISTRY_PROXY_REMOTEURL=https://registry-1.docker.io", "REGISTRY_STORAGE_DELETE_ENABLED=true"},
		Labels: map[string]string{LabelManaged: "true", LabelRole: "mirror"},
	}, &container.HostConfig{
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		Mounts:        []mount.Mount{{Type: mount.TypeVolume, Source: mirrorVolume, Target: "/var/lib/registry"}},
	}, &network.NetworkingConfig{EndpointsConfig: map[string]*network.EndpointSettings{mirrorNetwork: {Aliases: []string{mirrorName}}}}, nil, mirrorName)
	if err != nil {
		return fmt.Errorf("create the registry mirror: %w", err)
	}
	if err := p.cli.ContainerStart(ctx, mirrorName, container.StartOptions{}); err != nil {
		return fmt.Errorf("start the registry mirror: %w", err)
	}
	return nil
}

func (p *Pool) ensureNetwork(ctx context.Context, name string, internal bool) error {
	if _, err := p.cli.NetworkInspect(ctx, name, network.InspectOptions{}); err == nil {
		return nil
	}
	_, err := p.cli.NetworkCreate(ctx, name, network.CreateOptions{Driver: "bridge", Internal: internal, Labels: map[string]string{LabelManaged: "true"}})
	if err != nil && !cerrdefs.IsConflict(err) {
		return fmt.Errorf("create network %s: %w", name, err)
	}
	return nil
}

// volumeToken makes each created volume's LabelVolume token unique within
// the process; time.Now supplies uniqueness across restarts.
var volumeToken atomic.Uint64

// newVolumeLabels labels a managed volume with a unique incarnation token.
func newVolumeLabels() map[string]string {
	return map[string]string{
		LabelManaged: "true",
		LabelVolume:  fmt.Sprintf("%d-%d", time.Now().UnixNano(), volumeToken.Add(1)),
	}
}

// managedVolume returns the named managed volume, creating it when missing.
func (p *Pool) managedVolume(ctx context.Context, name string) (volume.Volume, error) {
	v, err := p.cli.VolumeInspect(ctx, name)
	if err == nil {
		return v, nil
	}
	if !cerrdefs.IsNotFound(err) {
		return volume.Volume{}, fmt.Errorf("inspect volume %s: %w", name, err)
	}
	created, err := p.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: newVolumeLabels()})
	if err != nil {
		return volume.Volume{}, fmt.Errorf("create volume %s: %w", name, err)
	}
	return created, nil
}

// volumeIdentity identifies one incarnation of a named volume: volumes
// created by Pitlane carry a unique token, while volumes from older versions
// or other tools fall back to Docker's CreatedAt.
func volumeIdentity(v volume.Volume) string {
	if id := v.Labels[LabelVolume]; id != "" {
		return id
	}
	return "created:" + v.CreatedAt
}

// createVolume creates a managed volume unless it exists.
func (p *Pool) createVolume(ctx context.Context, name string) error {
	if _, err := p.cli.VolumeInspect(ctx, name); err == nil {
		return nil
	}
	if _, err := p.cli.VolumeCreate(ctx, volume.CreateOptions{Name: name, Labels: newVolumeLabels()}); err != nil {
		return fmt.Errorf("create volume %s: %w", name, err)
	}
	return nil
}

// volumeInitCall is an in-flight volume preparation shared by concurrent
// ensureVolume callers for the same volume. err is set before done is closed.
type volumeInitCall struct {
	done chan struct{}
	err  error
}

// ensureVolume creates a volume and makes its root writable by the runner
// user. The prepared memo records the volume identity and is checked on every
// call: a volume recreated under the same name must be prepared again instead
// of being left root-owned. An external replacement racing the runner start
// cannot be excluded atomically; the runner startup check still restores mount
// ownership, while the replacement's labels remain whatever its creator set.
func (p *Pool) ensureVolume(ctx context.Context, name string) error {
	v, err := p.cli.VolumeInspect(ctx, name)
	if err == nil {
		id := volumeIdentity(v)
		p.mu.Lock()
		prepared, ok := p.chowned[name]
		p.mu.Unlock()
		if ok && prepared == id {
			return nil
		}
	} else if !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("inspect volume %s: %w", name, err)
	}

	p.mu.Lock()
	if p.volInit == nil {
		p.volInit = map[string]*volumeInitCall{}
	}
	call := p.volInit[name]
	if call != nil {
		p.mu.Unlock()
		select {
		case <-call.done:
			return call.err
		case <-ctx.Done():
			return fmt.Errorf("prepare volume %s: %w", name, ctx.Err())
		}
	}
	changed := false
	if _, ok := p.chowned[name]; ok {
		changed = true
	}
	call = &volumeInitCall{done: make(chan struct{})}
	p.volInit[name] = call
	p.mu.Unlock()
	if changed {
		p.log.Info("volume missing or recreated, preparing it again", "volume", name)
	}

	err = p.initVolume(ctx, name)
	call.err = err
	p.mu.Lock()
	if p.volInit[name] == call {
		delete(p.volInit, name)
	}
	p.mu.Unlock()
	close(call.done)
	return err
}

// initVolume creates the named volume if needed, chowns its root with a
// checked init container and records the volume identity as prepared. Callers
// serialize it per volume through ensureVolume.
func (p *Pool) initVolume(ctx context.Context, name string) error {
	v, err := p.managedVolume(ctx, name)
	if err != nil {
		return err
	}
	id := volumeIdentity(v)
	cfg := p.Config()
	c, err := p.cli.ContainerCreate(ctx, &container.Config{
		Image: cfg.RunnerImage, User: "root", Entrypoint: []string{"chown", runnerUID, "/v"},
		Labels: map[string]string{LabelManaged: "true", LabelRole: "init"},
	}, &container.HostConfig{Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: name, Target: "/v"}}}, nil, nil, "")
	if err != nil {
		return fmt.Errorf("prepare volume %s: %w", name, err)
	}
	defer p.Remove(context.WithoutCancel(ctx), c.ID)
	if err := p.cli.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
		return fmt.Errorf("prepare volume %s: %w", name, err)
	}
	code, err := p.waitContainer(ctx, c.ID)
	if err != nil {
		return fmt.Errorf("prepare volume %s: wait: %w", name, err)
	}
	if code != 0 {
		return fmt.Errorf("prepare volume %s: chown failed (exit code %d)", name, code)
	}
	p.mu.Lock()
	p.chowned[name] = id
	p.mu.Unlock()
	return nil
}

// DiskUsage returns the bytes used by each slot's Docker data volume.
func (p *Pool) DiskUsage(ctx context.Context) map[string]int64 {
	du, err := p.cli.DiskUsage(ctx, types.DiskUsageOptions{Types: []types.DiskUsageObject{types.VolumeObject}})
	out := map[string]int64{}
	if err != nil {
		return out
	}
	for _, v := range du.Volumes {
		if v.Labels[LabelManaged] == "true" && v.UsageData != nil {
			out[v.Name] = v.UsageData.Size
		}
	}
	return out
}

// waitContainer waits for container id to stop and returns its exit code and
// any wait error, including an error reported in the daemon's wait response.
func (p *Pool) waitContainer(ctx context.Context, id string) (int64, error) {
	statusCh, errCh := p.cli.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case st, ok := <-statusCh:
		if !ok {
			return -1, errors.New("wait status channel closed")
		}
		if st.Error != nil {
			msg := st.Error.Message
			if msg == "" {
				msg = "container reported an error"
			}
			return st.StatusCode, errors.New(msg)
		}
		return st.StatusCode, nil
	case err, ok := <-errCh:
		if !ok {
			return -1, errors.New("wait error channel closed")
		}
		if err == nil {
			return -1, errors.New("wait failed without an error")
		}
		return -1, err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

// Wait blocks until the container exits and returns its exit code. It returns
// -1 when the wait fails or the daemon reports an error.
func (p *Pool) Wait(ctx context.Context, id string) int64 {
	code, err := p.waitContainer(ctx, id)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("wait for container", "container", id, "error", err)
		}
		return -1
	}
	return code
}

// Remove deletes a container. A container already gone, or already being
// removed (a scale-down and the runner's own exit race), is not an error;
// any other failure is logged (the container stays until the next restart
// finds it).
func (p *Pool) Remove(ctx context.Context, id string) {
	if err := p.cli.ContainerRemove(ctx, id, container.RemoveOptions{Force: true}); err != nil && !cerrdefs.IsNotFound(err) && !cerrdefs.IsConflict(err) {
		p.log.Warn("remove container", "container", id, "error", err)
	}
}

// alreadyConnected reports whether a NetworkConnect error only means that the
// container is already on the network.
func alreadyConnected(err error) bool {
	return cerrdefs.IsConflict(err) || strings.Contains(err.Error(), "already exists")
}
