# Docker-in-Docker (dind) image for Codefresh

## Cleaner

The image runs `dind-cleaner`, a space manager for the Docker data root. It keeps free space above a level you set by removing the least recently used images, volumes and build cache, and only when space is needed. It also sets BuildKit's garbage collection to remove build cache only when the disk is nearly full, and cleans up when the pod stops.

See [dind-cleaner/README.md](dind-cleaner/README.md) for how it works, the configuration variables and how to read its log.

## Tests

Run these from the repository root.

- `make test` runs the unit tests.
- `make docker-behaviour` builds the image and runs the Docker behaviour tests. They check what the cleaner relies on in Docker and BuildKit, with the cleaner off.
- `make integration` builds the image and runs all integration tests. They need a Docker engine that allows privileged containers and take about ten minutes. `make integration TEST_IMAGE=<image>` tests an existing image and builds nothing.
