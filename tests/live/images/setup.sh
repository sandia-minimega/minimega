# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
# rights in this software.
#
# shellcheck shell=bash
#
# Sourced by run.sh for the images group: build the images that the examples of
# the documentation name, with the vmbetter, miniccc, and minirouter of the
# image under test. vmbetter needs root, mounts, and NBD, hence --privileged.

BUILD="${MM_BASE}/images"
BUILD_LOGS="${ARTIFACTS}/logs/images"
build_start=$(date +%s)

# misc/vmbetter.bash and the symlinks in the overlays expect a source tree with
# the programs in bin/
mkdir -p "${BUILD}/bin" "${BUILD}/misc" "${BUILD_LOGS}" || die "unable to create ${BUILD}"
cp -R "${ROOT_DIR}/misc/vmbetter.bash" "${ROOT_DIR}/misc/vmbetter_configs" "${BUILD}/misc/" \
    || die "unable to copy the vmbetter configurations"
cp "${SCRIPT_DIR}/${GROUP}/client.conf" "${BUILD}/misc/vmbetter_configs/" || die "unable to copy client.conf"
for program in vmbetter miniccc minirouter; do
    docker cp "${CONTAINER}:/opt/minimega/bin/${program}" "${BUILD}/bin/" || die "no ${program} in ${IMAGE}"
done

# Chapter 2 tells the reader to change the branch: default.conf names packages
# that the current stable release lacks. The mirror is the one guest.sh uses.
MIRROR=http://deb.debian.org/debian
sed -i -e 's/^branch=stable$/branch=bookworm/' -e "s#^mirror=.*#mirror=${MIRROR}#" "${BUILD}/misc/vmbetter.bash"
for line in branch=bookworm "mirror=${MIRROR}"; do
    grep -qx "${line}" "${BUILD}/misc/vmbetter.bash" || die "vmbetter.bash has no line ${line}"
done

# Each build is a debootstrap, and dpkg syncs to disk after each package, so
# /tmp is a tmpfs. The builds need about 7 GB, and no VM runs yet.
log "building the images for the documentation examples"
docker run --rm --privileged \
    --tmpfs /tmp:rw,exec,suid,dev,mode=1777,size=12g \
    -v /dev:/dev -v /lib/modules:/lib/modules:ro \
    -v "${BUILD}:/src" -v "${BUILD_LOGS}:/logs" -w /src -e MIRROR="${MIRROR}" \
    "${IMAGE}" bash -c '
        # the packages that articles/vmbetter.md names, and what the image lacks
        export DEBIAN_FRONTEND=noninteractive
        if ! { apt-get update && apt-get install -y --no-install-recommends \
            debootstrap extlinux syslinux-common squashfs-tools genisoimage qemu-utils \
            debian-archive-keyring fdisk kmod; } > /logs/tools.log 2>&1; then
            tail -30 /logs/tools.log
            exit 1
        fi

        # build <name> <command>...: run one build, and show the end of its log
        # if it fails
        build() {
            local name=$1 start=$SECONDS
            shift
            if ! "$@" > "/logs/${name}.log" 2>&1; then
                echo "${name} build failed after $((SECONDS - start))s:"
                tail -40 "/logs/${name}.log"
                return 1
            fi
            echo "built ${name} in $((SECONDS - start))s"
        }

        for name in miniccc minirouter minicccfs minirouterfs; do
            build "${name}" bash misc/vmbetter.bash "${name}" &
        done
        build client bin/vmbetter -level info -mirror "${MIRROR}" -branch bookworm -disk -size 4G misc/vmbetter_configs/client.conf &

        # exiting this shell stops the container, and with it the other builds
        for _ in 1 2 3 4 5; do
            wait -n || exit 1
        done
    ' || die "an image build failed (see ${BUILD_LOGS})"

# minimega logs why a container failed to launch at the debug level only
mm log level debug || die "unable to set the log level"

# The names that the examples use. The chapter 17 test unpacks minicccfs.
mv "${BUILD}"/mini{ccc,router}.{kernel,initrd} "${BUILD}/minicccfs.tar.gz" "${BUILD}/minirouterfs" "${MM_FILES}/" \
    || die "an image is missing"
mv "${BUILD}/client.qcow2" "${MM_FILES}/client.qc2" || die "the disk image is missing"
for name in server router; do
    ln "${MM_FILES}/client.qc2" "${MM_FILES}/${name}.qc2" || die "unable to link ${name}.qc2"
done
docker exec "${CONTAINER}" ln -s "${MM_FILES}/minirouterfs" /root/uminirouterfs || die "unable to link /root/uminirouterfs"

rm -rf "${BUILD}"
log "built the images in $(($(date +%s) - build_start))s"
du -shc "${MM_FILES}"/*
