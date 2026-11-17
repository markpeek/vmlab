#!/bin/sh
set -eu
prefix=$1
destdir=$2
stage=$(mktemp -d "${TMPDIR:-/tmp}/vmlab-install.XXXXXX")
trap 'rm -rf "$stage"' EXIT HUP INT TERM
install -d "$destdir$prefix/bin" "$destdir$prefix/sbin" "$destdir$prefix/libexec" "$destdir$prefix/etc/rc.d"
install -m 0555 bin/vmlab "$destdir$prefix/bin/"
install -m 0555 bin/vmlabd "$destdir$prefix/sbin/"
install -m 0555 bin/vmlab-supervise bin/vmlab-console "$destdir$prefix/libexec/"
# PREFIX is a filesystem path, never a sed expression.
escaped_prefix=$(printf '%s' "$prefix" | sed 's/[&|\\]/\\&/g')
sed "s|/usr/local|$escaped_prefix|g" rc.d/vmlabd > "$stage/vmlabd"
sed "s|helper_root = \"/usr/local/libexec\"|helper_root = \"$escaped_prefix/libexec\"|" config/vmlab.toml.example > "$stage/vmlab.toml"
install -m 0555 "$stage/vmlabd" "$destdir$prefix/etc/rc.d/"
install -m 0640 "$stage/vmlab.toml" "$destdir$prefix/etc/vmlab.toml.example"
if [ ! -e "$destdir$prefix/etc/vmlab.toml" ]; then
 install -m 0640 "$stage/vmlab.toml" "$destdir$prefix/etc/vmlab.toml"
fi
