# To specify an alternate base image: --build-arg BASE_IMAGE="some/other/base_image:tag"
# To specify an alternate Go image: --build-arg GO_IMAGE="some/other/go_image:tag"
ARG BASE_IMAGE="ubuntu:24.04"
ARG GO_IMAGE="golang:1.24.13"
ARG PYTHON_IMAGE="python:3.13-slim"
# CHECKS=0 skips the unit tests of all.bash. The live test job uses it for a
# pull request, because the Test workflow runs them.
ARG CHECKS=1
# COVERAGE=1 builds minimega and miniweb again with coverage counters, after
# the normal build and the docs. The live test job uses it when it builds the
# image itself. Set GOCOVERDIR when you run such a binary.
ARG COVERAGE=0

# -- go builder --
FROM ${GO_IMAGE} AS gobuilder
ARG CHECKS

ENV DEBIAN_FRONTEND="noninteractive"
RUN apt-get update && apt-get install -y libpcap-dev

WORKDIR /minimega/

COPY . .

RUN if [ "${CHECKS}" = 0 ]; then ./scripts/check.bash && ./scripts/build.bash && ./scripts/doc.bash; else ./scripts/all.bash; fi

# pyapigen and apigen read the output of bin/minimega above. A coverage binary
# with no GOCOVERDIR prints a warning, so the coverage build replaces the two
# binaries only after them. The flags match scripts/build.bash.
ARG COVERAGE
RUN if [ "${COVERAGE}" = 1 ]; then \
      . ./VERSION \
      && ldflags="-s -w -X github.com/sandia-minimega/minimega/v2/internal/version.Version=${VERSION}" \
      && go build -cover -covermode=atomic -ldflags="${ldflags}" -o bin/minimega ./cmd/minimega \
      && go build -cover -covermode=atomic -ldflags="${ldflags}" -o bin/miniweb ./cmd/miniweb; \
    fi

# Resolve the LICENSES symlinks, which point into web/, as the packages do.
RUN mkdir -p /licenses && cp -rL LICENSE LICENSES /licenses/


# -- documentation builder --
FROM ${PYTHON_IMAGE} AS docbuilder

WORKDIR /minimega/

COPY zensical.toml ./
COPY doc/requirements.txt ./doc/requirements.txt
COPY scripts/zensical_build.py ./scripts/zensical_build.py
COPY doc/pygments_minimega ./doc/pygments_minimega
COPY misc/social ./misc/social
RUN apt-get update \
  && apt-get install -y --no-install-recommends git pngquant \
  && rm -rf /var/lib/apt/lists/* \
  && pip install --no-cache-dir -r doc/requirements.txt

COPY --from=gobuilder /minimega/doc/content ./doc/content
COPY --from=gobuilder /minimega/doc/includes ./doc/includes
COPY --from=gobuilder /minimega/doc/overrides ./doc/overrides
COPY --from=gobuilder /minimega/lib/minimega.py ./lib/minimega.py
COPY --from=gobuilder /minimega/.git ./.git
RUN python scripts/zensical_build.py build --strict


# -- Firecracker download --
# Downloads the firecracker and jailer binaries of FIRECRACKER_VERSION from
# github.com and checks the tarball against FIRECRACKER_SHA256, or against the
# .sha256.txt file of the release when that is empty. Change the two arguments
# together. An empty FIRECRACKER_VERSION builds the image without Firecracker.
FROM ${BASE_IMAGE} AS fcfetch

ARG FIRECRACKER_VERSION="1.17.0"
ARG FIRECRACKER_SHA256="06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558"

WORKDIR /tmp
RUN mkdir -p /fc \
  && if [ -n "${FIRECRACKER_VERSION}" ]; then \
    set -e; \
    export DEBIAN_FRONTEND=noninteractive; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl; \
    name="firecracker-v${FIRECRACKER_VERSION}-x86_64.tgz"; \
    url="https://github.com/firecracker-microvm/firecracker/releases/download/v${FIRECRACKER_VERSION}"; \
    curl -fsSLO "${url}/${name}"; \
    if [ -n "${FIRECRACKER_SHA256}" ]; then \
      echo "${FIRECRACKER_SHA256}  ${name}" > "${name}.sha256.txt"; \
    else \
      curl -fsSLO "${url}/${name}.sha256.txt"; \
    fi; \
    sha256sum -c "${name}.sha256.txt"; \
    tar xzf "${name}"; \
    dir="release-v${FIRECRACKER_VERSION}-x86_64"; \
    install -m 0755 "${dir}/firecracker-v${FIRECRACKER_VERSION}-x86_64" /fc/firecracker; \
    install -m 0755 "${dir}/jailer-v${FIRECRACKER_VERSION}-x86_64" /fc/jailer; \
  fi


# -- minimega image --
FROM ${BASE_IMAGE}

ENV DEBIAN_FRONTEND="noninteractive" \
    PATH="$PATH:/opt/minimega/bin"

# acl (setfacl), dmsetup: for the disks of Firecracker VMs, which also need
# iproute2 and qemu-utils.
# libxkbfile1: the Android emulator (vm launch android, with the Android SDK
# mounted into the container) links against it.
# cpio: vmbetter and passwordify unpack and pack initramfs images with it.
RUN apt-get update \
  && apt-get install -y \
    acl bash-completion dmsetup dnsmasq iproute2 isc-dhcp-client \
    cpio less libpcap-dev ntfs-3g openssh-client \
    openvswitch-switch qemu-system-x86 qemu-utils \
    iptables ffmpeg \
    libxkbfile1 \
  && apt-get autoremove -y \
  && apt-get clean -y \
  && rm -rf /var/lib/apt/lists/* \
  && rm -rf /var/cache/apt/archives/*

# Copy all binaries, including tools such as vmbetter, rfbplay and vncdrone
# While this includes some tools like minitest that generally aren't
# needed in a deployment, the disk utilization difference is minimal,
# and ensures any future tools get included in the Docker image.
COPY --from=gobuilder /minimega/bin/ /opt/minimega/bin/
COPY --from=gobuilder /licenses/ /usr/share/doc/minimega/

# /fc is empty when FIRECRACKER_VERSION is empty.
COPY --from=fcfetch /fc/ /usr/local/bin/

# Pre-generate the bash tab-completion script so it's available out of the
# box for interactive shells inside the container (e.g. `docker exec -it
# minimega bash`), picked up automatically via the bash-completion package
# installed above.
RUN mkdir -p /usr/share/bash-completion/completions \
  && /opt/minimega/bin/minimega -completion bash > /usr/share/bash-completion/completions/minimega

# As the minimega API changes, so does the minimega.py generated file. Given
# this, let's go ahead and also include the lib directory so we can grab the
# updated Python package from the Docker image.
COPY --from=gobuilder /minimega/lib       /opt/minimega/lib

# Copy files from source tree
COPY ./web /opt/minimega/web
COPY --from=docbuilder /minimega/site /opt/minimega/web/docs
COPY ./docker/mm /usr/local/bin/mm
COPY ./docker/start-minimega.sh /start-minimega.sh

RUN ln -s /opt/minimega/web/docs /opt/minimega/docs \
  && chmod +x /usr/local/bin/mm \
  && chmod +x /start-minimega.sh

WORKDIR /opt/minimega

# 9000: the mesh (TCP) and its discovery (UDP). 9001: miniweb.
EXPOSE 9000/tcp 9000/udp 9001/tcp

CMD ["/start-minimega.sh"]
