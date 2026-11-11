#!/bin/sh
set -eu
prefix=$1
destdir=$2
stage=$(mktemp -d "${TMPDIR:-/tmp}/blg-install.XXXXXX")
trap 'rm -rf "$stage"' EXIT HUP INT TERM
install -d "$destdir$prefix/bin" "$destdir$prefix/sbin" "$destdir$prefix/libexec" "$destdir$prefix/etc/rc.d"
install -m 0555 bin/bhyve-lab "$destdir$prefix/bin/"
install -m 0555 bin/bhyve-labd "$destdir$prefix/sbin/"
install -m 0555 bin/bhyve-lab-supervise bin/bhyve-lab-console "$destdir$prefix/libexec/"
# PREFIX is a filesystem path, never a sed expression.
escaped_prefix=$(printf '%s' "$prefix" | sed 's/[&|\\]/\\&/g')
sed "s|/usr/local|$escaped_prefix|g" rc.d/bhyve_labd > "$stage/bhyve_labd"
sed "s|helper_root = \"/usr/local/libexec\"|helper_root = \"$escaped_prefix/libexec\"|" config/bhyve-lab.toml.example > "$stage/bhyve-lab.toml"
install -m 0555 "$stage/bhyve_labd" "$destdir$prefix/etc/rc.d/"
install -m 0640 "$stage/bhyve-lab.toml" "$destdir$prefix/etc/bhyve-lab.toml.example"
if [ ! -e "$destdir$prefix/etc/bhyve-lab.toml" ]; then
 install -m 0640 "$stage/bhyve-lab.toml" "$destdir$prefix/etc/bhyve-lab.toml"
fi
