# Docker Hub mirror

When **Docker Hub mirror** is on (the default), Pitlane runs a pull-through
cache container named `pitlane-mirror` from the pinned `registry:2` image
(distribution 2.8.3; see [images.go](../internal/pool/images.go)). The
container mounts the `pitlane-mirror-data` volume at `/var/lib/registry`, and
every slot daemon uses it with `--registry-mirror=http://pitlane-mirror:5000`.
The cache is global: it is not split per GitHub owner and it keeps Docker Hub
manifests and blobs between jobs.

## Limitations

- **No size limit.** Pitlane and the registry image have no size setting or
  byte quota for the mirror, and **Minimum free disk space** maintenance does
  not evict `pitlane-mirror-data` (see [Configuration](configuration.md)). A
  burst of distinct pulls can fill Docker's filesystem in less than a day.
- **Time expiry only.** Distribution 2.8.3 expires cached manifests and blobs
  168 hours after a cache miss stores them. The TTL is hard-coded in this image
  (not configurable through Pitlane), and cache hits do not refresh it. Expiry
  is asynchronous with no drain of active pulls; a failed expiry is logged and
  dropped, and manifest payload blobs may remain until garbage collection. Keep
  `REGISTRY_STORAGE_DELETE_ENABLED=true` (Pitlane sets it) or expiry cannot
  delete cached blobs.
- **Shared host filesystem.** `pitlane-mirror-data` lives on the Docker host's
  data filesystem (`DockerRootDir`, `/var/lib/docker` by default), separately
  from per-slot RAM disks. Its size is not reported as a Pitlane metric.
- **Existing container is reused.** Pitlane starts an existing
  `pitlane-mirror` container as-is; changing the pinned image or settings in
  Pitlane does not recreate it. Turning **Docker Hub mirror** off does not stop
  or delete the existing container or volume either.

## Safe inspection

These commands are read-only and can run on the Docker host while Pitlane is
serving jobs. If a name does not exist, the mirror is not configured on this
host.

```sh
docker inspect pitlane-mirror --format 'status={{.State.Status}} image={{.Config.Image}} id={{.Image}}'
docker inspect pitlane-mirror --format '{{json .Config.Env}} {{json .Mounts}}'
docker inspect pitlane-mirror --format '{{json .HostConfig}}'
docker volume inspect pitlane-mirror-data --format '{{json .Mountpoint}}'

MOUNT=$(docker volume inspect pitlane-mirror-data --format '{{.Mountpoint}}')
df -hT "$MOUNT"
df -i "$MOUNT"
docker system df -v
# Optional and slower: walk the whole volume to measure its current size.
du -sh "$MOUNT"

# Cached-entry expiry schedule (the file is written after the first cache
# miss; jq is a convenient host-side viewer, not required inside the image).
docker exec pitlane-mirror cat /var/lib/registry/scheduler-state.json 2>/dev/null | jq . || true
docker logs pitlane-mirror --since 168h 2>&1 | grep -E 'scheduler|Adding new|Deleting blob|deleting manifest|level=error' || true
```

Use `docker info --format '{{.DockerRootDir}}'` to confirm which host
filesystem holds the volume. In a containerized controller, run these commands
on the Docker host: Pitlane's container may not see the host's `/var/lib/docker`
or the volume mountpoint.

## Quiesced maintenance

The mirror supports only time expiry and registry garbage collection; Pitlane
runs neither automatically. Stop the mirror and drain pulls before running
registry maintenance:

1. Disable every repository and organization target in **Repositories** (or
   otherwise stop GitHub from assigning new jobs), then wait for all running
   jobs to finish on the dashboard or **Jobs** page. Pitlane has no built-in
   mirror drain/maintenance mode; do not stop healthy running jobs unless you
   accept failing them. While the mirror is stopped, any image pull that
   reaches it will fail.
2. Stop the mirror container and run a regular `garbage-collect` pass on the
   same volume using the same registry image:

   ```sh
   docker stop pitlane-mirror
   IMAGE=$(docker inspect --format '{{.Image}}' pitlane-mirror)
   docker run --rm \
     -v pitlane-mirror-data:/var/lib/registry \
     "$IMAGE" garbage-collect /etc/docker/registry/config.yml
   docker start pitlane-mirror
   ```

   Add `--dry-run` after `garbage-collect` to list what would be removed first.
   Regular garbage collection removes only unreferenced data (for example
   manifest payload blobs left after TTL expiry). It does not delete cached
   tagged manifests or their layers, so it does not immediately shrink a live
   cache; those entries remain until their 168-hour TTL expires or the volume
   is reset.

3. Re-enable the targets disabled in step 1. Check `docker ps` and
   `docker logs pitlane-mirror` that the mirror is running again before
   resuming jobs.

### Cautions

- Never delete files under `/var/lib/registry` directly. Use the registry
  maintenance commands above.
- Do not use `garbage-collect --delete-untagged`: in a pull-through cache,
  multi-architecture image indexes have untagged child manifests; that flag can
  delete those child manifests and their config/layer blobs while the tagged
  index still references them.
- Do not rely on `maintenance.readonly` as a fence for a running proxy cache.
  In distribution 2.8.3, cache-miss GET requests still write to storage even
  when the HTTP handlers are read-only, and setting only the readonly
  environment variable on this image fails at startup. Stop the mirror and
  quiesce pulls as above.

## Resetting the cache

If unreferenced data, TTL-expired entries, or sizing make the cache unusable
and you accept losing all cached mirror content, replace the whole volume
while no pulls are active:

```sh
docker stop pitlane-mirror
docker rm pitlane-mirror
docker volume rm pitlane-mirror-data
# With **Docker Hub mirror** enabled in Settings, restart Pitlane so it
# creates a fresh mirror container and an empty volume:
sudo systemctl restart pitlane     # or: docker compose restart pitlane
```

The next pulls go to Docker Hub and repopulate the cache (expect slower pulls
and upstream rate limits). This is an explicit operator reset, not automatic
low-disk reclaim. If the mirror setting was off, enable it in **Settings**
after the restart.
