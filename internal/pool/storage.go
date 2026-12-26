package pool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/docker/docker/api/types/container"
)

// DiskStats is the capacity of one filesystem in bytes and inodes. Inode
// totals of 0 mean the filesystem did not report inode counts (unknown).
type DiskStats struct {
	TotalBytes  int64
	FreeBytes   int64
	TotalInodes int64
	FreeInodes  int64
}

// inodesExhausted reports whether the filesystem has no free inodes left.
// Unknown inode counts are never treated as exhausted.
func (u DiskStats) inodesExhausted() bool {
	return u.TotalInodes > 0 && u.FreeInodes <= 0
}

// low reports whether the filesystem is confirmed below minFree bytes or out
// of inodes.
func (u DiskStats) low(minFree int64) bool {
	return u.FreeBytes < minFree || u.inodesExhausted()
}

// ramFull reports whether a slot's RAM disk is too full to admit another job:
// at least ramFullPct percent used, or out of space or inodes.
func (u DiskStats) ramFull() bool {
	if u.TotalBytes <= 0 {
		return false // unknown capacity
	}
	if u.inodesExhausted() || u.FreeBytes <= 0 {
		return true
	}
	used := max(int64(0), u.TotalBytes-u.FreeBytes)
	return used*100 >= u.TotalBytes*int64(ramFullPct)
}

// errorNoDataDir means Docker's data directory cannot be reached from Pitlane.
var errorNoDataDir = errors.New("docker's data directory is not visible")

// DiskPath returns the filesystem whose free space Pitlane watches: Docker's
// configured data directory when visible, or, in a container, a mount of the
// same host filesystem. An unknown path is reported instead of measuring an
// unrelated filesystem.
func (p *Pool) DiskPath(ctx context.Context) (string, error) {
	root, err := p.dockerRootDir(ctx)
	if err != nil {
		return "", err
	}
	if root == "" {
		return p.dataDirPath(), nil
	}
	if p.host().inDocker() {
		if mapped := p.selfMountPath(ctx, root); mapped != "" {
			return mapped, nil
		}
		if p.cli != nil {
			return "", fmt.Errorf("%w: %s is not mounted in Pitlane's container", errorNoDataDir, root)
		}
	} else if _, err := os.Stat(root); err == nil {
		return root, nil
	}
	if p.cli == nil {
		// Tests construct a pool without a Docker client; keep the fallback.
		return p.dataDirPath(), nil
	}
	return "", fmt.Errorf("%w: %s", errorNoDataDir, root)
}

// dockerRootDir returns Docker's configured data directory, cached once
// Docker reports it. Without a Docker client (tests), the host environment's
// path is used.
func (p *Pool) dockerRootDir(ctx context.Context) (string, error) {
	p.diskMu.Lock()
	root := p.dockerRoot
	p.diskMu.Unlock()
	if root != "" {
		return root, nil
	}
	if p.cli == nil {
		return p.host().dockerRoot, nil
	}
	info, err := p.cli.Info(ctx)
	if err != nil {
		return "", fmt.Errorf("docker info: %w", err)
	}
	root = info.DockerRootDir
	if root == "" {
		root = p.host().dockerRoot
	}
	if root == "" {
		return "", fmt.Errorf("%w: Docker did not report DockerRootDir", errorNoDataDir)
	}
	p.diskMu.Lock()
	if p.dockerRoot == "" {
		p.dockerRoot = root
	}
	cached := p.dockerRoot
	p.diskMu.Unlock()
	return cached, nil
}

// dataDirPath is the fallback used when Docker's data directory is unknown.
func (p *Pool) dataDirPath() string {
	if f := p.Config().StateFile; f != "" {
		return filepath.Dir(f)
	}
	return "."
}

// selfMountPath maps root (a path on the Docker host) to a path visible in
// Pitlane's own container: a mount whose source is root or inside it, or a
// mount of a directory containing root.
func (p *Pool) selfMountPath(ctx context.Context, root string) string {
	mounts := p.selfMounts(ctx)
	for _, m := range mounts {
		if m.Source == "" || m.Destination == "" {
			continue
		}
		src, dst := filepath.Clean(m.Source), filepath.Clean(m.Destination)
		if rel, ok := pathWithin(root, src); ok {
			return filepath.Join(dst, rel)
		}
		if _, ok := pathWithin(src, root); ok {
			return dst
		}
	}
	return ""
}

// pathWithin returns path relative to dir when path is dir or below it.
func pathWithin(path, dir string) (string, bool) {
	path, dir = filepath.Clean(path), filepath.Clean(dir)
	if path == dir {
		return ".", true
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// selfMounts returns the mounts of Pitlane's container, looked up once. It
// is empty on the host or when the container cannot be inspected.
func (p *Pool) selfMounts(ctx context.Context) []container.MountPoint {
	p.diskMu.Lock()
	if p.selfMountsKnown {
		mounts := p.selfMountsList
		p.diskMu.Unlock()
		return mounts
	}
	p.diskMu.Unlock()
	if p.cli == nil {
		return nil
	}
	host, err := p.host().hostname()
	if err != nil {
		return nil
	}
	info, err := p.cli.ContainerInspect(ctx, host)
	if err != nil {
		return nil
	}
	p.diskMu.Lock()
	p.selfMountsList, p.selfMountsKnown = info.Mounts, true
	p.diskMu.Unlock()
	return info.Mounts
}

// DiskStats returns the bytes and inodes of the filesystem holding Docker's
// data.
func (p *Pool) DiskStats(ctx context.Context) (DiskStats, error) {
	path, err := p.DiskPath(ctx)
	if err != nil {
		return DiskStats{}, err
	}
	return p.host().statfs(path)
}

// DiskSpace returns the total and available bytes of Docker's filesystem.
func (p *Pool) DiskSpace(ctx context.Context) (total, free int64, err error) {
	st, err := p.DiskStats(ctx)
	return st.TotalBytes, st.FreeBytes, err
}

// hostDiskLow reports whether Docker's filesystem is confirmed below minGB free
// or out of inodes. Unknown telemetry never counts as pressure.
func (p *Pool) hostDiskLow(ctx context.Context, minGB int) bool {
	if minGB <= 0 {
		return false
	}
	st, err := p.DiskStats(ctx)
	if err != nil {
		return false
	}
	return st.low(int64(minGB) << 30)
}

// ramSpaceScript prints the slot RAM disk's total/free bytes and inodes, one
// key=value per line (see parseRAMUsage).
const ramSpaceScript = `df -Pk ` + ramDir + ` | awk 'NR==2{print "bytes_total=" $2*1024; print "bytes_free=" $4*1024}'; ` +
	`df -Pi ` + ramDir + ` | awk 'NR==2{print "inodes_total=" $2; print "inodes_free=" $4}'`

// ramDiskUsage measures the RAM disk of slot i inside its daemon.
func (p *Pool) ramDiskUsage(ctx context.Context, slot int) (DiskStats, error) {
	out, code, err := p.ops().exec(ctx, slotName(slot), ramSpaceScript)
	switch {
	case err != nil:
		return DiskStats{}, fmt.Errorf("measure RAM disk of slot %d: %w", slot, err)
	case code != 0:
		return DiskStats{}, fmt.Errorf("measure RAM disk of slot %d: %w", slot, errExit(code))
	}
	u, err := parseRAMUsage(out)
	if err != nil {
		return DiskStats{}, fmt.Errorf("measure RAM disk of slot %d: %w", slot, err)
	}
	return u, nil
}

// parseRAMUsage reads the key=value output of ramSpaceScript. Missing or
// unreadable byte counts are an error; missing inodes stay unknown.
func parseRAMUsage(out string) (DiskStats, error) {
	vals := map[string]int64{}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "bytes_total", "bytes_free", "inodes_total", "inodes_free":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				vals[k] = n
			}
		}
	}
	total, okTotal := vals["bytes_total"]
	free, okFree := vals["bytes_free"]
	if !okTotal || !okFree || total <= 0 || free < 0 || free > total {
		return DiskStats{}, errors.New("unreadable RAM disk usage")
	}
	u := DiskStats{TotalBytes: total, FreeBytes: free}
	if it, ok := vals["inodes_total"]; ok {
		if in, ok := vals["inodes_free"]; ok {
			u.TotalInodes, u.FreeInodes = it, in
		}
	}
	return u, nil
}
