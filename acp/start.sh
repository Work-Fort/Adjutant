#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
#
# Interim start step (wi_67154c95). The image starts as root, as design
# wi_b3fc4cb1 requires, but the runner does not yet drop to UID 999 by itself
# (build item 2). Until it does, a root start runs the runner exactly as before,
# as the agent user 1000:1000 with no groups, no capabilities and no_new_privs,
# so starting as root grants no process any privilege. A start as any other
# user (docker run --user 1000:1000) runs the runner unchanged.
#
# Keep this file the same in acp/ and native/.
set -eu
if [ "$(id -u)" = 0 ]; then
  exec /usr/bin/setpriv --reuid=1000 --regid=1000 --clear-groups \
    --inh-caps=-all --ambient-caps=-all --bounding-set=-all --no-new-privs \
    -- "$@"
fi
exec "$@"
