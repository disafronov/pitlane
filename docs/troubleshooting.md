# Troubleshooting

**Jobs stay queued.**
- Check the label: `runs-on: pitlane` must match the label shown in **Repositories**.
- Check the target status in **Repositories**. `error` shows the GitHub error, often that the App is not installed on that repository.
- All slots busy? The dashboard shows jobs waiting for a slot. Raise **Parallel jobs**.
- `waiting for memory`: a slot is free but the job's predicted memory does not fit next to the running jobs (see [Scheduling](how-it-works.md#scheduling)). It starts when one of them finishes. Add RAM, lower the **Memory reserve**, or turn memory admission off if the predictions are too high (the dashboard shows each slot's prediction next to its real use).
- `waiting for a strict slot`: a strict job (public repository) waits for a slot reserved for strict jobs, an empty one, or a warm slot whose owner keeps another one, instead of wiping an owner's last warm cache. Raise **Reserved slots for strict jobs**, or set it to 0 to let strict jobs take any slot.
- `waiting for disk space`: the filesystem this job would write to is below **Minimum free disk space** (or has no free inodes), or its slot's RAM disk is full. See [Disk space](how-it-works.md#disk-space). Already-started warm runners are not re-checked when GitHub assigns them a job; set **Warm runners** to 0 if disk pressure is expected between job starts.

**Jobs show no CPU or memory usage.**
Pitlane reads usage from cgroup v2, so some hosts have no data. Check with
`stat -fc %T /sys/fs/cgroup`: `cgroup2fs` is v2, `tmpfs` is v1. Nothing is recorded on:
- a host on cgroup v1;
- Docker Desktop or rootless Docker;
- Pitlane running in a container that does not see the host's `/sys/fs/cgroup`;
- runners adopted after a Pitlane restart.

Jobs still run normally. See [Resource usage per job](how-it-works.md#resource-usage-per-job).

**A slot is in `error`.**
Usually privileged containers are not allowed. On Proxmox, the LXC needs
`nesting=1,keyctl=1`. Check `journalctl -u pitlane` and `docker logs pitlane-slot-0`.

**Jobs are slow: check the storage driver of the slots.**
Each slot runs its own Docker daemon. Pitlane reads its storage driver when
the slot starts and, when it is not `overlay2` (or `overlayfs`, the name the
containerd snapshotter gives it), logs a warning and shows the driver as a
badge on the slot in the dashboard. `/api/state` returns it as `storageDriver`.

The two drivers you will usually see instead are `vfs` and `fuse-overlayfs`.
`vfs` copies every layer each time a container starts, and `fuse-overlayfs`
runs in user space. Both are much slower than `overlay2` for jobs that pull
images, build them, or touch many files. A daemon falls back to them when the
filesystem under its data directory does not support overlay, for example a
Docker nested in an LXC container on ZFS.

A slot's data lives in the `pitlane-slot-N-docker` volume, inside the data
directory of the host's Docker (`/var/lib/docker` by default). Put that
directory on a native ext4 or xfs filesystem. For a Proxmox LXC container on
ZFS, use a mount point backed by ext4 or xfs storage (or a volume formatted as
ext4/xfs) for `/var/lib/docker`.

Do it when no job runs: disable the repositories in **Repositories** or wait
for the running jobs to finish, and check the dashboard. The steps below stop
Docker and remove the slots, which kills any job still running.

1. Stop Pitlane and Docker.
2. Move the content of `/var/lib/docker` to the new filesystem. Mounting over
   it without that hides the existing data. You can also drop it: slot caches
   are rebuilt, but images and volumes of other containers are lost.
3. Mount the new filesystem on `/var/lib/docker`, then start Docker.
4. Remove the slots and their Docker volumes so they are recreated on the new
   filesystem: `docker rm -f pitlane-slot-N && docker volume rm pitlane-slot-N-docker`
   for each slot.
5. Start Pitlane.

**Jobs are slow on a slow disk, even with `overlay2`.**
Check `/proc/pressure/io` on the host: a high `full` value while CPU pressure
stays low means jobs wait for the disk. Steps that write thousands of small
files (`pnpm install`, `pnpm deploy` in a Dockerfile, image builds) suffer most
on rotational disks. Set **RAM disk per slot** in Settings: each slot then keeps
its Docker data and workspace in memory. Size it so that one job's images,
build cache and workspace fit, and lower the number of slots if the host's
memory is not enough for all of them; Settings shows the total.

A job that fills the RAM disk fails with `no space left on device`, and Pitlane
logs `the job filled the slot's RAM disk`. After the job, the slot drops its
images and build cache when the RAM disk stays half full, and is rebuilt empty
when the cleanup cannot free it. A slot on a RAM disk whose daemon does not use
`overlay2` goes to `error`: turn the RAM disk off.

**`tar: … Cannot open: File exists`, then `Failed to restore`, in a Go job.**
`actions/setup-go` (or `actions/cache` on the Go module cache) extracts its
archive over the modules that earlier jobs left on the slot, and Go makes those
files read-only. The job goes on, but the extraction can take several minutes.
Set `cache: false` on `actions/setup-go`: the modules and the build cache are
already on local disk. When the workflow also runs on GitHub-hosted runners,
skip the cache step only if `$(go env GOMODCACHE)/cache/download` exists, as
[Pitlane's own CI does](https://github.com/TuroYT/pitlane/blob/main/.github/actions/setup/action.yml).

**`services:` or `container:` jobs fail.**
Make sure you did not override `DOCKER_HOST` in the workflow. Service ports are
reachable on `localhost`.

**Disk fills up.**
Lower **Build cache kept per slot**, or reduce the number of slots. Volumes of
retired slots beyond the new slot count are reclaimed when the disk is low (keep
**Minimum free disk space** above 0). To reset a slot's cache entirely:
`docker rm -f pitlane-slot-N && docker volume rm pitlane-slot-N-docker`, then
restart Pitlane.

**The runner version is too old.**
GitHub refuses runners that are too old. Upgrade Pitlane: each release pins a
recent runner image. With a custom runner image, rebuild it on a recent
`ghcr.io/actions/actions-runner` and update **Runner image** in the settings.

**Sign-in fails with a redirect error.**
The **Public URL** must match the GitHub App's callback URL
(`<base url>/auth/callback`). Edit it in the App settings on GitHub if you changed the address.

**Logs.** `journalctl -u pitlane -f` (systemd) or `docker compose logs -f pitlane`.
Use `PITLANE_LOG_LEVEL=debug` for more detail.

**Multi-architecture builds (`docker/setup-qemu-action`) fail with `exec format error`.**
Pitlane mounts `binfmt_misc` and registers the QEMU emulators when it starts
(this is needed in unprivileged LXC containers, where nothing else keeps
`binfmt_misc` mounted). If the log says `binfmt_misc not mountable`, Pitlane
runs in a container that may not mount it (e.g. Docker Compose without extra
privileges): run it with systemd on the host, or keep multi-arch jobs on
GitHub-hosted runners.

**Windows or macOS jobs.** Pitlane only provides Linux runners; keep
`windows-latest` / `macos-latest` jobs on GitHub-hosted runners.
