# DHI source: https://hub.docker.com/repository/docker/octopusdeploy/dhi-golang
FROM octopusdeploy/dhi-golang:1.27.4-alpine3.24-dev@sha256:bf1266761bd7284f31bbfdcde647fda676f725c69038927eb552a17825f8cea2 AS golang


FROM golang AS cleaner
WORKDIR /go/src/github.com/codefresh-io/dind-cleaner/
COPY dind-cleaner/go.mod dind-cleaner/go.sum ./
RUN go mod download
COPY dind-cleaner/cmd ./cmd/
COPY dind-cleaner/internal ./internal/
RUN CGO_ENABLED=0 go build -o /usr/local/bin/dind-cleaner ./cmd \
  && rm -rf /go/pkg


FROM golang AS bbolt
RUN go install go.etcd.io/bbolt/cmd/bbolt@latest


FROM golang AS fuse-overlayfs
RUN apk add --no-cache fuse-overlayfs


# DHI source: https://hub.docker.com/repository/docker/octopusdeploy/dhi-node-exporter
FROM octopusdeploy/dhi-node-exporter:1.13.1-alpine3.24@sha256:b61294d85447ad7e38f9f95b662f041e8fe97214f30e51cc880d78106221bd4f AS node-exporter


# DHI source: https://hub.docker.com/repository/docker/octopusdeploy/dhi-docker-dind
FROM octopusdeploy/dhi-docker-dind:29.10.1-alpine_cf-classic-dind@sha256:d85e7e9bea4661981c04e40ed747b2eade888186df30916b5ab1cc5f3b1bddc2 AS prod
# DHI images declare no volumes. Without one the data root sits on the container's overlay filesystem, where overlay2 cannot be mounted.
VOLUME /var/lib/docker
# The DHI image ships dind's modprobe wrapper at /usr/bin/modprobe, so the wrapper's final
# `exec modprobe` (with /usr/local stripped from PATH) resolves to itself and loops forever.
# This restores the upstream layout: wrapper in /usr/local/bin, real busybox modprobe on the fallback PATH.
RUN rm /usr/local/bin/modprobe \
  && mv /usr/bin/modprobe /usr/local/bin/modprobe \
  && ln -s /bin/busybox /usr/bin/modprobe
# Backward compatibility with kernels that do not support `iptables-nft`. Check #CR-23033 for details.
RUN ln -sf xtables-legacy-multi /usr/sbin/iptables \
  && ln -sf xtables-legacy-multi /usr/sbin/ip6tables
# Add fuse-overlayfs for compatibility with rootless. Volumes created with rootless might use fuse-overlay formatted volumes.
# If those volumes are later used by dind that runs with root it'll require fuse-overlay to be able to read the volume.
COPY --from=fuse-overlayfs /usr/bin/fuse-overlayfs /usr/bin/
COPY --from=fuse-overlayfs /usr/lib/libfuse3.so.4 /usr/lib/
COPY --from=node-exporter /usr/bin/node_exporter /bin/
COPY --from=bbolt /go/bin/bbolt /bin/
COPY --from=cleaner /usr/local/bin/dind-cleaner /bin/
WORKDIR /dind
COPY run.sh ./
COPY docker ./docker/
COPY monitor ./monitor/
ENTRYPOINT ["./run.sh"]
