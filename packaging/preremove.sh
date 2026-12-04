#!/bin/sh
# The .deb's prerm and the .rpm's %preun (cli/.goreleaser.yaml). Removing the
# package without `ronja-outpost uninstall` would leave the service restarting
# a program that is gone, so removal uninstalls it; an upgrade keeps it. dpkg
# passes remove (upgrade on an upgrade), rpm the number of versions left
# after the transaction (0 on removal).
set -e
prog=/usr/bin/ronja-outpost
case "$1" in
remove | purge | 0)
  # Nothing can uninstall without the program, and failing here would only
  # keep a package whose program is gone.
  [ -x "$prog" ] || exit 0
  "$prog" uninstall || {
    echo "ronja-outpost: the package stays installed because 'ronja-outpost uninstall' failed (above). Run 'sudo $prog uninstall' to see why, fix that, then remove the package again." >&2
    exit 1
  }
  ;;
esac
