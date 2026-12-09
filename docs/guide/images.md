# Runner images

A runner image is what boots in each microVM: a Linux kernel and an ext4 root
file system with GitHub's runner, published to a registry as an OCI artifact.
fc-scaleset runs any image that meets the
[runner contract](/design/09-runner-images#the-contract), whoever built it.

![What the host and the guest each do, from boot to exit](../diagrams/runner-contract.svg)

## The stock images

[pipelineorbit/fc-runner-images](https://github.com/pipelineorbit/fc-runner-images)
publishes Ubuntu images every week, with the runner, Docker, the cloud CLIs
and the usual build tools, like GitHub-hosted runners without the language
runtimes:

```text
ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest
ghcr.io/pipelineorbit/fc-runner-images/ubuntu-26.04:latest
```

`latest` moves with every build. Pin a digest
(`...ubuntu-24.04@sha256:...`) to choose when a new build reaches your
runners.

## What's in the artifact

| Layer | Media type | Required |
|---|---|---|
| Kernel: `vmlinux`, an uncompressed x86_64 ELF kernel, compressed with zstd | `application/vnd.pipelineorbit.firecracker.kernel.v1+zstd` | yes |
| Root file system: `rootfs.ext4`, compressed with zstd | `application/vnd.pipelineorbit.firecracker.rootfs.ext4.v1+zstd` | yes |
| Image info: `image.json`, a JSON object about the image | `application/vnd.pipelineorbit.firecracker.image-info.v1+json` | no |

The artifact type, `application/vnd.pipelineorbit.firecracker.image.v1`, says
which version of the contract the image meets. The kernel and root file system
layers each declare their size uncompressed in the annotation
`vnd.pipelineorbit.firecracker.uncompressed-size`. fc-scaleset refuses an
image without it, or whose compressed layers are bigger than their declared
sizes can explain, and stops a layer that decompresses to more than it
declares. That bounds what a pull writes to what the image says up front,
which may still be large (a root file system may declare up to 16 TiB), so
make sure the disk has room for the images you pull.

You rarely build this by hand: `fc-scaleset image push` and fc-runner-images'
`build.sh push` both make it from a directory.

## Pull an image to a directory

To look inside an image, or start your own from it:

```sh
fc-scaleset image pull --image ghcr.io/pipelineorbit/fc-runner-images/ubuntu-24.04:latest --dir ubuntu-24.04
```

This writes `vmlinux`, `rootfs.ext4` (a sparse file: it takes only the space
its data needs) and `image.json`, and needs no root or KVM. It never replaces
files that are already there.

## Build your own

From least work to most:

1. **Change fc-runner-images.** Fork it, change the Dockerfile and provision
   scripts, and build with `./build.sh image 24.04`. You keep its kernel,
   `fc-runner` and smoke test.
2. **Bring your own root file system.** Any x86_64 Linux distribution that
   can do what [the contract](/design/09-runner-images#what-the-guest-does)
   asks: read the metadata, start the runner, print
   `fc-runner: listening`, and reboot when the runner exits. Reuse the stock
   kernel from `image pull --dir`.
3. **Bring your own kernel too**, starting from fc-runner-images' kernel
   config.

## Push an image

```sh
fc-scaleset image push \
  --image registry.example.com/runners/ubuntu-24.04:dev \
  --dir ubuntu-24.04 \
  --annotation org.opencontainers.image.source=https://github.com/acme/runner-images
```

`image push`:

- checks that `vmlinux` is an x86_64 ELF kernel and `rootfs.ext4` is ext4;
- compresses both with zstd and declares their sizes;
- adds `image.json`, if the directory has one, and takes the image's version
  from it;
- pushes with the registry credentials in your Docker config file
  (`docker login` or `oras login`), and prints the digest.

It needs no root or KVM. A registry on `localhost` or `127.0.0.1` is reached
over plain HTTP, so `docker run -d -p 127.0.0.1:5000:5000 registry:2` is
enough to try things out.

## Test an image

On an x86_64 Linux machine with KVM, drain and stop any agent first, then
apply its network rules with `fc-scaleset agent network apply`. Never run
smoke beside a running agent: the rules cover one tap prefix, and applying
rules for another replaces the agent's. After an agent install, pass its
Firecracker and jailer paths explicitly (replace `VERSION` with the
installed version):

```sh
sudo fc-scaleset smoke --image ubuntu-24.04 \
  --firecracker /var/lib/fc-scaleset/bin/firecracker-VERSION/firecracker \
  --jailer /var/lib/fc-scaleset/bin/firecracker-VERSION/jailer
```

`--image` accepts a directory as above or an OCI artifact reference.
See the [host smoke procedure](../../host/README.md#smoke-test).

`smoke` boots the image with `{"smoke": true}` as its metadata, and the guest
runs its own checks instead of a runner. Then point a scale set kept for the
purpose at the image, and run real jobs on it.
