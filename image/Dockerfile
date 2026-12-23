# syntax=docker/dockerfile:1
#
# Official Docker mode image. The build context is a release directory that
# holds the Linux archives and their .sha256 files produced by
# `devtools run release:cli`; the image never compiles devtools itself.
# Base images are pinned by multi-platform index digest (linux/amd64, linux/arm64).

ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979
ARG DOCKER_CLI_IMAGE=docker:29.10.2-cli@sha256:cc8dfc3346c62e18fef4a763004e6a4a09edbe23c2796b5a531bc416fea27439
ARG COMPOSE_IMAGE=docker/compose-bin:v5.8.1@sha256:37ba7d58d1177e10aa5a1bd0053aab6b8c4e09f20f24f5f27b5684bd430164cb

FROM ${DOCKER_CLI_IMAGE} AS docker-cli
FROM ${COMPOSE_IMAGE} AS compose

FROM ${DEBIAN_IMAGE} AS release
ARG TARGETARCH
ARG VERSION
COPY devtools_${VERSION}_linux_${TARGETARCH}.tar.gz devtools_${VERSION}_linux_${TARGETARCH}.tar.gz.sha256 /release/
WORKDIR /release
RUN test -n "${VERSION}" \
 && sha256sum --check --strict "devtools_${VERSION}_linux_${TARGETARCH}.tar.gz.sha256" \
 && tar -xzf "devtools_${VERSION}_linux_${TARGETARCH}.tar.gz" devtools \
 && test -x devtools

FROM ${DEBIAN_IMAGE}
ARG VERSION
ARG COMMIT
ARG SOURCE=https://github.com/jinyongp/devtools
LABEL org.opencontainers.image.title="devtools" \
      org.opencontainers.image.description="Devtools Docker mode services" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.source="${SOURCE}" \
      org.opencontainers.image.licenses="MIT"
COPY --from=docker-cli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=compose /docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=release /release/devtools /usr/local/bin/devtools
# Every Docker mode guidance line runs `dvt`; the archive carries only
# `devtools` because the installer and Homebrew create that link elsewhere.
# The state and socket directories are owned by UID 1000 so that fresh named
# volumes mounted there start writable for the service user.
RUN ln -s devtools /usr/local/bin/dvt \
 && groupadd --gid 1000 devtools \
 && useradd --uid 1000 --gid 1000 --home-dir /home/devtools --create-home --shell /usr/sbin/nologin devtools \
 && install -d -o 1000 -g 1000 -m 0700 /var/lib/devtools /var/lib/devtools/config /var/lib/devtools/data /var/lib/devtools/cache /var/lib/devtools/docker /run/dvt-serve /run/dvt-control \
 && install -d -o 1000 -g 1000 -m 0755 /workspace
# DEVTOOLS_DOCKER_MODE sends `project` and `run` for Compose targets to the
# docker-control service, which holds the engine socket.
ENV XDG_CONFIG_HOME=/var/lib/devtools/config \
    XDG_DATA_HOME=/var/lib/devtools/data \
    XDG_CACHE_HOME=/var/lib/devtools/cache \
    DOCKER_CONFIG=/var/lib/devtools/docker \
    DEVTOOLS_DOCKER_MODE=1
USER 1000:1000
WORKDIR /workspace
ENTRYPOINT ["devtools"]
# Compose sets the service command, which names its project:
# ["docker", "serve", "--project", "${COMPOSE_PROJECT_NAME}"].
CMD ["docker", "--help"]
