# Copyright 2026 National Technology & Engineering Solutions of Sandia, LLC (NTESS).
# Under the terms of Contract DE-NA0003525 with NTESS, the U.S. Government retains certain
# rights in this software.
#
# shellcheck shell=bash
#
# Sourced by run.sh for the docs group: install the programs that the examples
# run on the minimega host and the image lacks, and load the kernel modules for
# "cc mount".

log "installing curl and swtpm in ${CONTAINER}"
docker exec -e DEBIAN_FRONTEND=noninteractive "${CONTAINER}" bash -euc '
    apt-get -o Acquire::Retries=3 update -qq
    apt-get -o Acquire::Retries=3 install -y -qq --no-install-recommends curl swtpm
' > "${ARTIFACTS}/logs/docs-setup.log" 2>&1 \
    || { tail -20 "${ARTIFACTS}/logs/docs-setup.log"; die "unable to install curl and swtpm in ${CONTAINER}"; }

# "cc mount" is a 9p mount over TCP by this host's kernel. Older kernels have
# no separate 9pnet_fd.
modprobe -a 9p 9pnet_fd 2>/dev/null || true
grep -qw 9p /proc/filesystems || log "warning: this kernel has no 9p filesystem, so the cc mount example fails"
