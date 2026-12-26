package pool

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
)

// keptRunnerImages is how many of the most recent runner images stay on the
// host whatever the configured one is: the one an update has just pulled, and
// the previous one, used when the next cannot be pulled (localRunnerImage) or
// after a rollback.
const keptRunnerImages = 2

// removeOldRunnerImages removes the runner images of former releases. Every
// update pulls a new one of about 4 GB, and nothing else ever removes them.
func (r *reclaim) removeOldRunnerImages(ctx context.Context) bool {
	refs, err := r.ops.oldRunnerImages(ctx)
	if err != nil {
		r.p.log.Error("list runner images", "error", err)
		return true
	}
	for _, ref := range refs {
		before := r.space.FreeBytes
		if err := r.ops.removeImage(ctx, ref); err != nil {
			r.p.log.Warn("remove runner image", "image", ref, "error", err)
			continue
		}
		if !r.measure("old runner image "+ref, before) {
			return false
		}
	}
	return true
}

// supersededRunnerImages returns the release tags of Pitlane's runner image
// that can go, oldest first: neither among the most recent, nor configured,
// nor used by a container. Other tags (built by hand) are never returned.
func supersededRunnerImages(images []image.Summary, configured string, used map[string]bool) []string {
	images = slices.Clone(images)
	sort.SliceStable(images, func(i, j int) bool { return images[i].Created > images[j].Created })
	var out []string
	recent := 0
	for _, im := range images {
		tags := slices.DeleteFunc(slices.Clone(im.RepoTags), func(t string) bool { return !isDefaultRunnerImage(t) })
		if len(tags) == 0 {
			continue
		}
		recent++
		if recent <= keptRunnerImages || used[im.ID] || isImage(im, configured) {
			continue
		}
		for _, tag := range tags {
			if !used[tag] {
				out = append(out, tag)
			}
		}
	}
	slices.Reverse(out)
	return out
}

// isImage reports whether ref (name:tag, name@digest or name:tag@digest)
// designates im.
func isImage(im image.Summary, ref string) bool {
	name, digest, pinned := strings.Cut(ref, "@")
	if !pinned {
		return slices.Contains(im.RepoTags, name)
	}
	return im.ID == digest || slices.ContainsFunc(im.RepoDigests, func(d string) bool { return strings.HasSuffix(d, "@"+digest) })
}

func (d dockerDiskOps) oldRunnerImages(ctx context.Context) ([]string, error) {
	images, err := d.p.cli.ImageList(ctx, image.ListOptions{Filters: filters.NewArgs(filters.Arg("reference", runnerRepo))})
	if err != nil {
		return nil, fmt.Errorf("list images: %w", err)
	}
	list, err := d.p.cli.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	used := map[string]bool{}
	for _, c := range list {
		used[c.Image], used[c.ImageID] = true, true
	}
	return supersededRunnerImages(images, d.p.Config().RunnerImage, used), nil
}

func (d dockerDiskOps) removeImage(ctx context.Context, ref string) error {
	// Not forced: Docker refuses to remove an image a container still uses.
	_, err := d.p.cli.ImageRemove(ctx, ref, image.RemoveOptions{PruneChildren: true})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	return err
}
