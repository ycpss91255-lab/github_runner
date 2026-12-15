# Deploying the scale-set listener under systemd (#108/#109)

Package and supervise the [scale-set listener](../listener/) as a host binary
under systemd (option a, [ADR-0001](../doc/adr/0001-ephemeral-jit-runners.md)).
The host needs **no Go toolchain**: the binary is built inside a golang
container (#108) and only the static binary plus its sibling shell scripts are
installed.

## 0. Read this first: what a workflow actually targets

**Workflows target a runner type by its `labels`. The scale set name is only an
identifier.** A workflow's `runs-on` is matched against the scale set's
**labels**, which are fixed when the scale set is created.

The name and the labels coincide only when the scale set was created with its
name as its single label. That is the default here when a runner type declares
no labels of its own, and it is exactly why the name *looks* like the routing
target when it is not.

Getting this wrong is the most expensive mistake available in this system,
because it produces no error at all: the job simply sits in `queued`. Note also
that the REST job status **stays `queued` even after a job has been assigned to
a scale set**, so `queued` on its own is not evidence of a routing failure.

Two ways to decide the labels, both explicit:

| Runner type declares | Scale set is created with | A workflow writes |
| --- | --- | --- |
| no `labels` | labels = exactly the scale set name | `runs-on: <scale-set-name>` |
| `labels: [a, b]` | labels = `a`, `b` verbatim (the name is never added) | `runs-on: [a, b]` |

Either way the labels are **written into the scale set explicitly** and recorded
in `runner-types.yaml`, so the configuration always states what the routing key
is. `scaleset-admin` prints the exact `runs-on:` line to paste; use what it
prints.

> **What has been confirmed.** A scale set created this way received and ran a
> real job end to end, which confirmed matching against the scale set's labels.
> It did not exercise a job requesting a *subset* of a multi-label scale set.
> Standard Actions semantics is that every label a job requests must be present
> on the runner, but that subset case is unverified here -- so have the workflow
> request exactly what `scaleset-admin` printed.

## The short way: one command

The deploy command builds and installs one listener instance for a runner
type. See section 3a for running several types on the same host.

```sh
sudo ./script/deploy-listener.sh --config-url https://github.com/<org> --type gpu --dry-run
sudo ./script/deploy-listener.sh --config-url https://github.com/<org> --type gpu
```

**What the scale set binds to.** `--config-url` takes either shape, and the
client tells them apart by path segments alone:

| URL | Scope |
| --- | --- |
| `https://github.com/<org>` | the organisation -- every repo in it can use the runner |
| `https://github.com/<owner>/<repo>` | that **one repository** |
| `https://github.com/enterprises/<name>` | the enterprise |

Repository scope is how a **personal repo** gets a self-hosted runner. GitHub has
no user-account scope -- there is no way to serve all of one account's repos with
a single runner -- so a personal repo gets its own, serving only itself. To share
one runner between several repos they have to live in the same organisation,
which is the only level where "many repos, one runner" exists.

Two things are weaker at repository scope, and they are worth knowing before
pointing a GPU host at a repo: there are no runner groups, so the per-repo and
per-workflow allowlists an organisation can impose do not exist, and there is no
organisation-level fork-PR approval gate. The host's exposure is otherwise
identical -- `docker` group membership is root-equivalent either way.

`--org-url` is still accepted as the former name of the same flag.

It covers both halves and says which is which: the **GitHub side** (create the
runner type's scale set, if it is not already there -- section 3c) and the
**local side** (build and install, service user and its engine access, the
per-type writable runner state tree, 0600 environment file, and systemd
instance in section 3a). It then verifies the listener
actually connected and is reporting capacity, and prints the exact `runs-on:`
line for your first job.

It is **idempotent**: every step detects what is already in place and skips it,
so re-running after a partial run or a config change is the normal way to use
it. On the second and later machines the scale set already exists, so nothing
outward needs to happen -- pass `--skip-github` and it does the local half only.

**A clean checkout needs no preparation.** The command reads the runner-type
config through `scaleset-admin` (section 3c) -- before every other step, and so
before the local half that installs it -- and it settles which binary that is by
itself: this checkout's `bin/`, else `PATH`, else `just build-admin`. Section 1
is therefore something the command does for you, not something to do first. A
first `--dry-run` may have to build that one binary to read the config at all,
and says so; it still installs nothing, changes nothing on GitHub and asks for
no token. Set `SCALESET_ADMIN_BIN` to name a particular binary instead, and
`LISTENER_BIN_DIR` (relative to the repository root, like the justfile's
`BIN_DIR`) to build somewhere other than `bin/`.

The admin token is **prompted for and never a flag**: `/proc/<pid>/cmdline` is
world-readable, so a token in an argument is a token any local user on the box
can read, and it would sit in shell history besides.

To remove all listener instances from this host: `sudo ./script/teardown-listener.sh`. It reverses
the local half only, and deliberately does not delete the scale set -- that is
shared by every machine serving the runner type, so retiring it is a separate
explicit act (`scaleset-admin delete`).

## 1. Build & install the binaries (#108)

```sh
# Build the static binaries inside a pinned golang container:
just build-listener                 # -> bin/scaleset-listener
just build-admin                    # -> bin/scaleset-admin

# Install both binaries + provision-job.sh + reap.sh + lib/ under PREFIX:
sudo just PREFIX=/opt/github-runner-listener install-listener
```

This lays down a self-contained tree the listener shells out against:

```
/opt/github-runner-listener/
├── bin/scaleset-listener           # the static binary systemd runs
├── bin/scaleset-admin              # create / delete a runner scale set
├── listener/provision-job.sh       # per-job container entrypoint
├── listener/reap.sh                # orphan-sweep entrypoint
├── listener/docker-gc.sh           # daily Docker GC of CI residue (section 5)
└── lib/*.sh                         # the bash seams those scripts source
```

## 2. Create the unprivileged service user

The unit runs as a dedicated non-root user (acceptance: never root). It must be
able to reach the container engine the provisioner uses. `deploy-listener.sh`
does both: it creates the user, and on a rootful docker host (no `podman` on
`PATH`, a `docker` group present) it adds the user to the `docker` group,
skipping a user that is already a member. Rootless podman needs no group, and a
missing `docker` group is reported rather than created. By hand:

```sh
sudo useradd --system --create-home --shell /usr/sbin/nologin ci-runner
# Rootful docker only:
sudo usermod -aG docker ci-runner
```

`docker` group membership is root-equivalent on the host.

### Host Docker socket opt-in

Socket access for jobs defaults to off. Set `docker_socket: /var/run/docker.sock`
on a trusted runner type to grant its jobs root-equivalent access to the host
Docker daemon. The listener passes an explicit empty value for types that leave
access off. For an opted-in type, the provisioner mounts the socket with `:Z`,
adds its host GID with `--group-add`, and keeps the other hardening flags.
Fork PRs are expected to be gated by
`approval_policy=all_external_contributors`. The provisioner also mounts a
per-job work folder at the same absolute path on the host and in the job.
It lives at `/opt/github-runner-listener/runners/work/jit-<job-id>.<random>` by
default, under the unit's `ReadWritePaths`. This lets the host daemon resolve
Compose bind mounts of the job checkout. The work folder is removed at job exit
or by the orphan sweep. See the
[listener README](../listener/README.md#host-docker-socket-opt-in-116) for details.

To prove an opted-in type end to end, dispatch the self-hosted smoke
workflow with its Docker check on. The check runs `docker run` with same-path
mounts, `docker build`, `docker buildx build --load`, and `docker compose run`
against the checkout. It fails if any of them cannot see the files:

```sh
# runs_on must match the type's labels exactly (section 0).
gh workflow run selfhosted-smoke.yaml --ref main \
  -f runs_on='["self-hosted","linux","cpu"]' -f docker=true
```

Leave `docker` at its default `false` for types without socket access.

## 2a. Create the writable runner state tree for a manual single-unit install

The unit runs under `ProtectSystem=strict`, which makes `/opt` read-only, and
grants back exactly `ReadWritePaths=/opt/github-runner-listener/runners`
(`RUNNER_HOME`): the per-job dirs go under its `work/` root and the job-history
ledger under `history/`. The directory has to exist and belong to the service
user; systemd refuses to start the unit when a `ReadWritePaths` entry is
missing. Create this tree for the legacy unit in section 4:

```sh
sudo install -d -m 0750 -o ci-runner -g ci-runner \
  /opt/github-runner-listener/runners /opt/github-runner-listener/runners/work
```

## 3. Provide the token for a manual single-unit install (#109)

The scale-set admin token is **never** baked into the unit, passed on the
command line, or logged — it is read from a root-only EnvironmentFile:

```sh
sudo install -d -m 0755 /etc/github-runner-listener
sudo install -m 0600 deploy/scaleset-listener.env.sample \
  /etc/github-runner-listener/scaleset-listener.env
sudo "${EDITOR:-vi}" /etc/github-runner-listener/scaleset-listener.env
# Fill in GITHUB_CONFIG_URL, GITHUB_TOKEN, SCALE_SET_OWNER, and SCALE_SET_NAME.
# SCALE_SET_NAME names a scale set; it is NOT what workflows target (section 0).
# Verify it is 0600 and root-owned:
sudo stat -c '%a %U' /etc/github-runner-listener/scaleset-listener.env   # -> 600 root
```

The listener defaults the session owner to the hostname, then a generated UUID.
It looks for its scripts under `${LISTENER_PREFIX}/listener` by default. To
override a script in the environment file, use an absolute path. The deploy
script fills absent or empty settings on reruns and replaces relative script
paths with absolute installed paths. It derives a missing owner from
`hostname` and fails if that lookup fails or returns an empty value. If an existing environment
file has a mode other than 0600, deployment warns that the token may have been
exposed and should be rotated, then restores mode 0600.

## 3a. Deploy one listener instance per runner type (#110/#112/#113)

Each entry in the **runner-type config** maps one runner type to one
homogeneous scale set (labels, image, device passthrough, runtime, build tool,
concurrency); adding a type is a new entry, not a code change.
Concurrency is reactive live-admission by default — the count is derived from
live host headroom, not configured, and the only knob is `reserve` percent
([ADR-0005](../doc/adr/0005-reactive-live-admission.md)); a GPU type opts into
shared-GPU admission by declared VRAM with `mode: vram`
([ADR-0007](../doc/adr/0007-declared-job-vram.md)), and the older one-job-per-GPU
device-count sizing (`mode: auto`) stays valid. The Go listener is the authoritative
parser ([ADR-0003](../doc/adr/0003-go-bash-boundary.md)).

**Declaring job cores (cpu types, [ADR-0006](../doc/adr/0006-declared-job-cores.md)).**
A cpu job tells the listener how many cores it uses by adding one label to
`runs-on`:

```yaml
runs-on: [self-hosted, linux, x64, cpu, cpu-cores-all]               # whole host, runs alone
runs-on: [self-hosted, linux, x64, cpu, cpu-cores-4]                 # 4 cores, 16 GB (default)
runs-on: [self-hosted, linux, x64, cpu, cpu-cores-2, ram-gb-32]      # 2 cores, 32 GB
runs-on: [self-hosted, linux, x64, cpu]                              # no label: 1 core, 4 GB
```

A job declares cores with `cpu-cores-<N>` (1, 2, 4 ... 64, 96 or `all`). Its RAM
defaults to 4 GB per core, the ratio of GitHub's larger runners; a job that
needs a different amount adds `ram-gb-<N>` (1, 2, 4 ... 1024, 2048 or `all`).
The listener charges each job against two budgets,
`floor(nproc * (1 - reserve))` cores and `floor(mem_gib * (1 - reserve))` GB
(7 cores and 27 GB on an 8-core, 30 GB host at reserve 10), and starts a job
only while what is running plus its own fits both. A value above the host runs
the job alone. A job's labels must be a subset of the scale set's, so the cpu
type lists every allowed value. GitHub fixes a scale
set's labels when it is created, so adding labels means recreating the set on
each host, when the host is idle:

```sh
sudo systemctl stop scaleset-listener@cpu
sudo bash -c 'set -a; . /etc/github-runner-listener/cpu.env; set +a
  A=/opt/github-runner-listener/bin/scaleset-admin
  C="--config /etc/github-runner-listener/runner-types.yaml --type cpu"
  $A delete --yes $C && $A create $C'
sudo systemctl start scaleset-listener@cpu
```

`scaleset-admin sync-labels` tries an in-place update first and fails, naming
these steps, when GitHub keeps the old labels.

**Declaring job VRAM (gpu types, [ADR-0007](../doc/adr/0007-declared-job-vram.md)).**
A gpu job under `mode: vram` tells the listener how much VRAM it uses with one
`runs-on` label, so several jobs can share one GPU:

```yaml
runs-on: [self-hosted, linux, x64, gpu, vram-gb-4]     # 4 GiB, shares a GPU
runs-on: [self-hosted, linux, x64, gpu, vram-gb-all]   # the whole GPU
runs-on: [self-hosted, linux, x64, gpu]                # no label: the whole GPU
```

The supported values are 1, 2, 4, 8, 12, 16, 32, 64, 128 and `all`. Labels
are case-insensitive. When several labels are set, the largest wins. Jobs
without a VRAM label hold an entire GPU. Each GPU has a budget of `floor(vram_gib * (1 - reserve / 100))`
GiB (25 on an RTX 5090, 12 on an RTX 2000 Ada, at the default reserve of 20,
which is also the minimum). The listener starts a job on the lowest-index GPU
where what is running plus its declaration fits the budget and the live free
VRAM `nvidia-smi` reports, which also counts work the listener did not start,
is still at least `reserve`. A value above a GPU's budget takes that whole GPU.
The job receives `NVIDIA_VISIBLE_DEVICES=<index>` and only its
`/dev/nvidia<minor>` node plus shared control nodes. List every GPU's device
node in the type's `devices` and configure the NVIDIA runtime as in the
sample. If the probe fails, admission falls back to one whole-GPU job per
previously detected GPU. Before the first successful reading, one unpinned
job can run at a time, and it retains exclusive access until exit.
The scale set must advertise the `vram-gb-*` labels. Recreate the gpu set
while idle as above (`--type gpu`).

Nothing caps a job's real VRAM use (the fleet's GPUs have no MIG, and MPS or
HAMi limits only CUDA while Isaac/Kit render through Vulkan), shared jobs also
share the GPU's compute and run slower, and Isaac jobs need `pid: host` (#80).
The job history ledger records `gpu_index`, `vram_charged_gb` (after
clamping), `gpu_used_peak_mib` and `vram_peak_scope=whole_gpu` for pinned jobs.
The peak may include other jobs, display usage, and driver usage. To estimate
a job's own usage, sample it on an otherwise idle GPU. If sampling fails the
peak is empty. Unpinned fallback jobs record `vram_peak_scope=unavailable`.

**Reading the budget inside the job (#185).** A gpu job container gets its
share as environment variables, set on the container and never written to the
JIT credential file:

| Variable | Pinned job | Unpinned fallback job | cpu job |
|---|---|---|---|
| `RUNNER_VRAM_GB` | GiB charged on its GPU | `unknown` | not set |
| `RUNNER_VRAM_TOTAL_GB` | GiB of that card, rounded down | not set | not set |
| `NVIDIA_VISIBLE_DEVICES` | the pinned GPU index | image default | image default |

A step can turn the budget into a fraction of the card it sees, for example
with PyTorch:

```python
import os, torch
total = int(os.environ["RUNNER_VRAM_TOTAL_GB"])
share = int(os.environ["RUNNER_VRAM_GB"])
torch.cuda.set_per_process_memory_fraction(share / total, device=0)
```

This is cooperative, not a limit (see below). Guard for `unknown` or an unset
variable and skip the call there. Steps that run as separate containers through
the host Docker socket do not inherit these variables: pass them on with
`docker run -e RUNNER_VRAM_GB -e RUNNER_VRAM_TOTAL_GB -e NVIDIA_VISIBLE_DEVICES ...`.

```sh
sudo install -m 0644 deploy/runner-types.sample.yaml \
  /etc/github-runner-listener/runner-types.yaml
sudo "${EDITOR:-vi}" /etc/github-runner-listener/runner-types.yaml
```

The shipped sample defines a **GPU** type with precise device passthrough and
concurrency based on the detected GPU count, and a **CPU** type. Deploy both
on the same host using their names. Omit `--skip-github` if the CPU scale set
still needs to be created.

```sh
sudo ./script/deploy-listener.sh --config-url https://github.com/<org> --type gpu
sudo ./script/deploy-listener.sh --config-url https://github.com/<org> --type cpu --skip-github
journalctl -u scaleset-listener@gpu.service -f
```

The deploy command installs the shared `scaleset-listener@.service` template
and enables `scaleset-listener@<type>.service` for each deployed type. When
deploy replaces the template, it reloads systemd and restarts all active
instances that use it. It creates the token
file `/etc/github-runner-listener/<type>.env` at mode 0600 and sets
`RUNNER_TYPE`, `RUNNER_HOME`, and `RUNNER_MANAGED_BY`. Each instance can
write to its own `/opt/github-runner-listener/runners/<type>` tree, with jobs
in `work/` and ledger data in `history/`. The reaper prunes temporary
directories under `RUNNER_HOME/work` by default. It sweeps containers whose
`managed-by` label matches `RUNNER_MANAGED_BY`. The default label value is
`github-runner-listener-<type>`. Keep any overrides distinct among listeners
that share a container engine. All types sharing a template use the same
`--prefix`, `--etc`, and `--user` settings.

Pass `--type` when the config defines multiple types. With a single entry,
deploy resolves its name through `scaleset-admin show`. Type names must match
`^[a-z0-9][a-z0-9_-]{0,62}$`. The names `work`, `history` and
`scaleset-listener` are reserved.

To remove just the CPU instance, preview and then confirm the local teardown.

```sh
sudo ./script/teardown-listener.sh --type cpu --dry-run
sudo ./script/teardown-listener.sh --type cpu
```

Typed teardown also removes the generated `runner-types-<type>.yaml` for that
type, if present. The template and shared installation stay in place while
another instance or the legacy unit remains. Omit `--type` to remove all
listeners and generated per-type configs from the host. The scale sets on
GitHub remain available to other hosts.

> **Live GPU validation is HITL.** The config, its loading, and auto-concurrency
> from the GPU count are exercised AFK (the detector is stubbed in the Go tests).
> A GPU job *actually running* needs a real GPU host with the NVIDIA stack — an
> operator step on the target host.

### Migrating a single-unit host

Run the deploy command for the type that the legacy listener serves. Use
`--dry-run` to preview the migration and `--skip-github` if the scale set
already exists. Deploy stops and disables `scaleset-listener.service`, removes
its unit file, and reloads systemd. It moves the legacy environment file
`/etc/github-runner-listener/scaleset-listener.env` to `<type>.env` and reuses
the existing token. If `<type>.env` already exists, deploy keeps it and
removes the legacy env file. It backfills settings and starts the instance.
If a later step fails after the legacy service stops, deploy prints a recovery
note on stderr. Fix the reported error and rerun deploy with the same options.

Deploy identifies the legacy type from `RUNNER_TYPE`, or from the only
configured type if that setting is empty. If you deploy another type first,
the legacy unit keeps serving its current type until you deploy that type.
Migration leaves `/opt/github-runner-listener/runners/work` in place.
The legacy history ledger stays at `<prefix>/runners/history`. To carry it
forward before migration, stop the legacy unit, create
`<prefix>/runners/<type>` if needed, and move the ledger to
`<prefix>/runners/<type>/history`. To move it afterward, stop the per-type
instance first and preserve any history it has already written.

The legacy unit has up to 120 seconds (`TimeoutStopSec`) to drain. Legacy job
containers that outlast the drain keep their original `managed-by` label
(`github-runner-listener` by default). The new instance's startup and
periodic sweeps only select its configured label, so containers with a
different legacy label need manual cleanup. Before removing them, verify
they belong to the retired listener and their jobs have ended. If the
migrated environment explicitly retains the legacy label, the new instance's
startup sweep can remove those containers as orphans.

## 3b. Build (or pin) the per-type runner images (#92: #120/#121/#122)

**CI publishes the self-built images.** The `runner images` workflow
(`.github/workflows/runner-images.yaml`) builds all three images on a
GitHub-hosted runner and pushes the following tags.

- `ghcr.io/ycpss91255-lab/runner-base:<runner-version>`
- `ghcr.io/ycpss91255-lab/gpu-runner:<runner-version>`
- `ghcr.io/ycpss91255-lab/runner-cpu:<runner-version>`

It runs on every push to `main` that changes `images/**`, and on demand:

```sh
# Publish now; runner_version is optional (empty = the resolved latest release).
gh workflow run runner-images.yaml --ref main -f runner_version=2.338.2
gh run watch "$(gh run list --workflow runner-images.yaml --limit 1 --json databaseId -q '.[0].databaseId')"
```

The run's **job summary** lists all three digests and ready-to-paste
`image:` lines for the GPU and CPU types. Pin the image by digest. Each
image carries an
`org.opencontainers.image.source` label linking the package to this repository,
and a signed build provenance attestation you can check with
`gh attestation verify oci://ghcr.io/ycpss91255-lab/gpu-runner@sha256:<digest> --repo ycpss91255-lab/github_runner`.
A pull request that touches `images/**` builds all three images without pushing.

> **First publish.** A package an organisation publishes for the first time is
> created **private**. Until an org owner makes it public (package settings ->
> Change visibility), a runner host must `docker login ghcr.io` with a token that
> has `read:packages` before it can pull the image.

The manual build below is the fallback, for a registry other than this
organisation's or when CI is unavailable.

**Self-built image, SEC-5 supply chain (#120).** Device/GPU types need a
self-built image because stock actions-runner images can't run GPU jobs. The
runner tarball baked into that image is obtained through the **same SEC-5 check
the host bootstrap uses** (`verify_runner_tarball`, strict) — a tampered mirror
/ MITM can never reach the image. The wrapper downloads + verifies on the host,
then hands the already-verified tarball to a digest-pinned, hermetic build:

```sh
# Build the SEC-5 base (gh is a prereq: the digest is verified strict).
# RUNNER_VERSION pins the version; omit for the resolved latest.
RUNNER_VERSION=2.338.2 \
  images/build-runner-image.sh --tag ghcr.io/your-org/runner-base:2.338.2
```

**GPU/device image, layered on the SEC-5 base (#121).** The CUDA/device stack
is layered on that base (so the runner stays the SEC-5-verified one). Both
`FROM`s are pinned by digest; the build is hermetic (the CUDA libs are copied
from a pinned `nvidia/cuda` image, no NVIDIA apt repo at build time):

```sh
docker build -f images/runner-gpu.Dockerfile \
  --build-arg RUNNER_BASE_IMAGE=ghcr.io/your-org/runner-base:2.338.2 \
  --build-arg RUNNER_VERSION=2.338.2 \
  -t ghcr.io/your-org/gpu-runner:2.338.2 .

# Push, then pin the runner-type config's `image:` by the resulting DIGEST:
docker push ghcr.io/your-org/gpu-runner:2.338.2
docker buildx imagetools inspect ghcr.io/your-org/gpu-runner:2.338.2   # copy Digest
# -> image: ghcr.io/your-org/gpu-runner@sha256:<digest>
```

**Docker CLI in the GPU image.** GPU workflows build and run containers on the
host Docker daemon, so the GPU image ships the static docker CLI (client only,
no daemon) from `download.docker.com`, checked against a pinned SHA-256, plus
the same Compose and Buildx plugins as the CPU image. The plugin install is a
block shared byte-for-byte with `images/runner-cpu.Dockerfile`; a bats test
fails if the two copies drift. The image bakes in no `docker` group. When a
type sets `docker_socket`, the provisioner adds the socket's host GID with
`--group-add`, which is what lets the `runner` user reach the daemon. To check
a local build:

```sh
docker run --rm gpu-runner:2.338.2 docker --version
docker run --rm gpu-runner:2.338.2 docker compose version
docker run --rm -v /var/run/docker.sock:/var/run/docker.sock \
  --group-add "$(stat -c %g /var/run/docker.sock)" gpu-runner:2.338.2 docker info
```

The first GPU image publish that carries the docker CLI is done and the
package is public: the sample gpu type pins
`ghcr.io/ycpss91255-lab/gpu-runner@sha256:2846d90a90e9e9bc7b4baecd856600445786d9bd2af63297ebd167910e467cd8`
(actions-runner 2.338.2). After each later publish of the gpu image, copy the
new `ghcr.io/ycpss91255-lab/gpu-runner@sha256:<digest>` line from the
workflow's job summary into the gpu type's `image:`, and uncomment
`docker_socket` only for trusted jobs.

**Baseline host tools in both images.** Workflow steps that are not in a
`container:` run on the runner image itself, and org workflows were written
for a full Ubuntu host. Both images therefore carry the same baseline, and
the runner-images workflow checks every tool with `command -v` in each built
image before it publishes:
`bash`, `curl`, `docker`, `git`, `gzip`, `jq`, `python3`, `sha256sum`, `ss`,
`tar`, `unzip`, `xz`. The packages come from one apt block shared
byte-for-byte by `images/runner-cpu.Dockerfile` and
`images/runner-gpu.Dockerfile`; to add a tool, add its package there, the
command to `RUNNER_TOOLS` in the workflow and the list in
`test/bats/unit/runner_image_tools.bats`, and name it here. A job that needs
anything else (a compiler, a test framework, a language runtime) should run
it in a container. To check a local build:

```sh
docker run --rm --entrypoint bash gpu-runner:2.338.2 -c \
  'for t; do command -v "$t" || echo "missing: $t"; done' \
  bash bash curl docker git gzip jq python3 sha256sum ss tar unzip xz
```

> **A GPU job actually executing is HITL.** The images *build* and are wired
> into the GPU runner-type config AFK; running a real GPU job needs a host with
> the NVIDIA driver + container runtime — an operator step on the target host.

**CPU image with Docker CLI plugins (#122).** The stock actions-runner image
lacks Docker Compose. `images/runner-cpu.Dockerfile` adds Compose v5.7.1 and
replaces the bundled Buildx with v0.39.0. The build verifies both binaries
against SHA-256 checksums from the official GitHub releases. The CPU tag
comes from the runner binary in the digest-pinned upstream image.
The workflow's `runner_version` input selects the base and GPU versions.

The first CPU image publish is done and the package is public. The sample's
CPU type pins it by digest (runner 2.338.2):

```yaml
image: ghcr.io/ycpss91255-lab/runner-cpu@sha256:15a5cc68b51769a21e35b641328a6a329a6a9f5533ca7eb42b7b47ba37749934
```

The workflow's job summary lists the digest of each publish. You can also look
up the published digest by tag.

```sh
docker buildx imagetools inspect ghcr.io/ycpss91255-lab/runner-cpu:2.338.2
```

To build and check the CPU image locally, run these commands from the repo root.

```sh
docker build -f images/runner-cpu.Dockerfile -t runner-cpu:2.338.2 .
docker run --rm runner-cpu:2.338.2 docker compose version
```

When bumping the stock digest in `images/runner-cpu.Dockerfile`, republish the
CPU image, then update the sample's runner-cpu digest, the
`# actions-runner X.Y.Z` version comments, and `RUNNER_VERSION_FALLBACK` in
`lib/runner-release.sh` together.

## 3c. Create the runner type's scale set on GitHub (`scaleset-admin`)

The listener **connects to** a scale set; it never creates one. Until this step
has run there is nothing for `SCALE_SET_NAME` / the type's `scale_set` to name,
and the listener exits telling you so.

`scaleset-admin` is driven by the same runner-type config the listener reads --
the name comes from the type's `scale_set` and the routing labels from its
`labels`, and neither can be passed as a flag. That is deliberate: it makes
`runner-types.yaml` the single source of truth for routing, so the config and
the live scale set cannot be made to disagree by a one-off command line.

```sh
export GITHUB_CONFIG_URL=https://github.com/<org>
read -rs GITHUB_TOKEN && export GITHUB_TOKEN   # scale-set admin scope
                                               # (prompted: never in argv or history)

# Preview first -- prints exactly what would be created on GitHub:
scaleset-admin create --config /etc/github-runner-listener/runner-types.yaml \
  --type gpu --dry-run

# Then create it. Running it again is a no-op that says so.
scaleset-admin create --config /etc/github-runner-listener/runner-types.yaml \
  --type gpu
```

It prints the literal line to paste into a workflow, which is the answer to the
question section 0 is about:

```
Workflows target this runner type by its LABELS (the name is only an identifier).
Paste into your workflow job:

    runs-on: [self-hosted, linux, gpu]
```

**Idempotent.** A second run over an existing scale set changes nothing,
reports the existing id, and exits 0 -- so standing up a second machine against
the same runner type needs no GitHub-side step at all. If the live scale set's
labels have drifted from the config, it says so loudly rather than reusing a
scale set nobody's config describes.

Options: `--group <name>` picks the runner group to act in (default: the
type's `runner_group`, else `Default`; a `--group` that contradicts a configured
`runner_group` is an error, because the listener looks in the config's group);
`--type` may be omitted when the config holds exactly one type. `create`,
`delete` and the listener all resolve the group by name and look the scale set
up **in that group only** -- see the next section for why.
`GITHUB_CONFIG_URL` and `GITHUB_TOKEN` are read from the environment and are
deliberately not flags -- a token in a flag is a token in the host process
table.

**Deleting is a separate, explicit act.** Nothing else in this repo deletes a
scale set; no install, teardown or uninstall path touches it. Removing it makes
every workflow targeting those labels stop being served, so it is its own verb
and it insists on `--yes`:

```sh
scaleset-admin delete --config /etc/github-runner-listener/runner-types.yaml \
  --type gpu --dry-run     # preview
scaleset-admin delete --config /etc/github-runner-listener/runner-types.yaml \
  --type gpu --yes
```

Deleting one that is not there succeeds as a no-op, so a teardown can be re-run.

### High availability: the same scale set name in one runner group per host

A job is assigned to a **scale set**, not to a machine. If that scale set's
only listener is down, the job waits for it -- another host whose listener is
up, with the very same labels, does not pick it up, because it serves a
different scale set. Giving every host its own scale set name (`cpu-kai`,
`cpu-samuel`, ...) therefore gives no failover at all.

GitHub's documented pattern for this is to deploy scale sets with the **same
name in different runner groups**: see the high availability section of
[Deploying runner scale sets with Actions Runner Controller](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/deploy-runner-scale-sets).
A scale set name is unique only within a runner group, so each host gets:

- its **own runner group** (for example `ci-kai`, `ci-samuel`, `ci-nuc-002`),
  created by an org owner beforehand -- this repo does not create groups;
- a scale set with the **same name** as every other host's (for example `cpu`);
- **identical labels**, so a workflow's `runs-on` matches every host's set and
  a job can land wherever a listener is up.

The group is recorded per runner type in the config, as `runner_group`, so
every tool acts on the same set:

```yaml
runner_types:
  - name: cpu
    scale_set: cpu
    runner_group: ci-kai        # this host's group; omit for Default
    labels: [self-hosted, linux, x64, cpu, cpu-cores-1, cpu-cores-2, cpu-cores-4, cpu-cores-8, cpu-cores-16, cpu-cores-32, cpu-cores-64, cpu-cores-96, cpu-cores-all, ram-gb-1, ram-gb-2, ram-gb-4, ram-gb-8, ram-gb-16, ram-gb-32, ram-gb-64, ram-gb-128, ram-gb-256, ram-gb-512, ram-gb-1024, ram-gb-2048, ram-gb-all]
    image: ghcr.io/ycpss91255-lab/runner-cpu@sha256:<digest>
```

- the listener resolves `runner_group` by name and looks its scale set up in
  that group only (a lookup across all groups is ambiguous once several hold a
  set named `cpu`); an unknown group is a startup error naming it, and the
  startup log line names the group;
- `scaleset-admin create` / `delete` act in that group, and `show` prints it as
  `runner_group=`;
- `script/deploy-listener.sh` defaults `--group` to it; an explicit `--group`
  that differs is written into the generated per-type config
  (`/etc/github-runner-listener/runner-types-<type>.yaml`) so the listener looks
  where the create went.

An omitted `runner_group` means `Default`, so an existing single-group install
keeps working unchanged.

The operator keeps the record of the fleet deployed this way (hosts, groups,
images and a restore log of every host change) outside the repository,
because it names hosts and accounts.

## 4. Install, enable & start the legacy unit by hand

Use this unit with the state tree and token file in sections 2a and 3 for a
manual single-listener install. The deploy command uses the template in
section 3a.

```sh
sudo install -m 0644 deploy/scaleset-listener.service \
  /etc/systemd/system/scaleset-listener.service
sudo systemctl daemon-reload
sudo systemctl enable --now scaleset-listener.service

# Watch it come up (the token never appears in the logs):
journalctl -u scaleset-listener -f
```

`Restart=always` (with a 5s backoff) keeps the listener supervised across a
clean drain (SIGTERM cancels the context, in-flight jobs drain within
`TimeoutStopSec`) or a transient error, so the host is never left without a
listener.

## 5. Docker GC of CI residue (daily timer)

On hosts where runner types use the host Docker socket, jobs leave residue the
ephemeral `--rm` lifecycle does not see: runner images pulled **by digest**
(an old digest stays behind after every image bump and is never "dangling", so
`docker image prune` does not take it) and empty Compose networks such as
`github_runner_default`. `script/deploy-listener.sh` therefore installs a
CI-owned collector, `listener/docker-gc.sh`, with a oneshot service and a daily
timer:

- `scaleset-listener-gc.service` runs
  `<prefix>/listener/docker-gc.sh --apply --etc <etc>` as root (it reads the
  runner-type configs and the `RUNNER_TYPES_CONFIG` key of the 0600 environment
  files to know which images to keep).
- `scaleset-listener-gc.timer` starts it daily (`Persistent=true`, up to 1h
  random delay).

What it removes, and only this:

- **Images** from `ghcr.io/ycpss91255-lab/runner-cpu`,
  `ghcr.io/ycpss91255-lab/gpu-runner`, `ghcr.io/ycpss91255-lab/runner-base` and
  `ghcr.io/actions/actions-runner` that have **no tag**, no digest belonging to
  another repository, a digest that appears on **no** `image:` line of a
  runner-type config, **no** container (running or stopped) created from them,
  and no `com.gitlab.*` label. Removal is by `repo@digest`, never forced. When
  no config with an `image:` line is found, the image pass refuses to run.
- **Networks** named `<project>_default` where `<project>` is on the project
  list, labelled `com.docker.compose.project=<project>`, with no attached
  container, no stopped container referencing them, no gitlab name or label,
  and created more than 24h ago.

The project list rule: Compose names a project after the directory it runs in,
and a job runs in its repository checkout, so the project of this repository is
`github_runner` (always listed). Add the checkout names of other repositories
whose jobs run `docker compose` on the host to
`<etc>/docker-gc-projects` (one per line, `#` comments allowed), to
`DOCKER_GC_PROJECTS`, or pass `--project <name>`.

It **never** removes volumes, buildx builders or the daemon build cache,
containers, images of any other repository, tagged images, or anything with a
gitlab label or name. Reclaiming the shared daemon build cache or other users'
images is out of scope for CI and needs the host owner's approval.

Every removal is one journal line with its own restore command:

```sh
sudo /opt/github-runner-listener/listener/docker-gc.sh          # dry run (default)
journalctl -u scaleset-listener-gc.service                       # what ran
# docker-gc: removed image ghcr.io/...@sha256:...; restore: docker pull ghcr.io/...@sha256:...
```

Turn it off, and back on (a redeploy keeps a disabled timer disabled; pass
`--no-docker-gc` to deploy without it):

```sh
sudo systemctl disable --now scaleset-listener-gc.timer
sudo systemctl enable --now scaleset-listener-gc.timer
```

`script/teardown-listener.sh` stops, disables and removes both units together
with the shared template.

## Troubleshooting

### Runner shows Listening for Jobs but jobs stay queued

The ephemeral JIT runners run with self-update disabled. Under the 30-day
rule in effect for this incident, GitHub refused to dispatch jobs to these
runners once a newer runner release had been available for more than 30 days.
The container could log "Listening for Jobs" while the job stayed queued
without an error. GitHub now documents the version-specific
`runtime_deprecates_at` field for checking when dispatch stops.
[GitHub runner software update policy](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners)

1. Run `docker inspect <runner-container>` on the listener host and check
   `Config.Image`. For a digest pin, look up the runner version in the
   corresponding image tag or the comment accompanying the pin. Compare it
   with the latest version on [the runner releases page](https://github.com/actions/runner/releases).
2. For CPU runners, run
   `docker buildx imagetools inspect ghcr.io/actions/actions-runner:<version>`
   for the new version and copy the top-level digest. For a self-built GPU
   image, rebuild and push it with the new `RUNNER_VERSION` following
   [section 3b](#3b-build-or-pin-the-per-type-runner-images-92-120121122),
   then use the published GPU image digest.
3. Update the affected `image:` pin in the host's `runner-types.yaml` and
   run `sudo systemctl restart scaleset-listener.service`.

## Verifying the unit file

The unit is checkable without a live install:

```sh
systemd-analyze verify deploy/scaleset-listener@.service deploy/scaleset-listener.service
```

> **Live install is HITL.** Enabling the unit on a real host needs that host,
> a real scale set, and a valid admin token (none exist in CI). The unit file,
> the env sample, and these steps are the deliverable; the live
> enable/verify is performed by an operator on the target host.
