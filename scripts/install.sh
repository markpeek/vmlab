#!/bin/sh
set -eu
prefix=$1
destdir=$2
os=${3:-$(uname -s)}
stage=$(mktemp -d "${TMPDIR:-/tmp}/vmlab-install.XXXXXX")
trap 'rm -rf "$stage"' EXIT HUP INT TERM
install -d "$destdir$prefix/bin" "$destdir$prefix/sbin" "$destdir$prefix/libexec" "$destdir$prefix/etc"
install -m 0555 bin/vmlab "$destdir$prefix/bin/"
install -m 0555 bin/vmlabd "$destdir$prefix/sbin/"
install -m 0555 bin/vmlab-supervise bin/vmlab-console "$destdir$prefix/libexec/"
# PREFIX is a filesystem path, never a sed expression.
escaped_prefix=$(printf '%s' "$prefix" | sed 's/[&|\\]/\\&/g')
sed "s|helper_root = \"/usr/local/libexec\"|helper_root = \"$escaped_prefix/libexec\"|" config/vmlab.toml.example > "$stage/vmlab.toml"
case "$os" in
FreeBSD)
	install -d "$destdir$prefix/etc/rc.d"
	sed "s|/usr/local|$escaped_prefix|g" rc.d/vmlabd > "$stage/vmlabd"
	install -m 0555 "$stage/vmlabd" "$destdir$prefix/etc/rc.d/"
	;;
Linux)
	install -d "$destdir$prefix/lib/systemd/system"
	sed "s|/usr/local|$escaped_prefix|g" systemd/vmlabd.service > "$stage/vmlabd.service"
	install -m 0444 "$stage/vmlabd.service" "$destdir$prefix/lib/systemd/system/"
	;;
*)
	echo "unsupported host OS $os" >&2
	exit 1
	;;
esac
install -d "$destdir$prefix/share/vmlab/guest/freebsd" "$destdir$prefix/share/vmlab/guest/linux"
install -m 0444 guest/freebsd/vmlab guest/freebsd/README.md "$destdir$prefix/share/vmlab/guest/freebsd/"
install -m 0444 guest/linux/README.md "$destdir$prefix/share/vmlab/guest/linux/"
install -m 0644 config/vmlab-squid-domains.txt "$destdir$prefix/etc/vmlab-squid-domains.txt.example"
if [ ! -e "$destdir$prefix/etc/vmlab-squid-domains.txt" ]; then
	install -m 0644 config/vmlab-squid-domains.txt "$destdir$prefix/etc/vmlab-squid-domains.txt"
fi
install -m 0640 "$stage/vmlab.toml" "$destdir$prefix/etc/vmlab.toml.example"
if [ ! -e "$destdir$prefix/etc/vmlab.toml" ]; then
	install -m 0640 "$stage/vmlab.toml" "$destdir$prefix/etc/vmlab.toml"
fi
