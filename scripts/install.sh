#!/bin/sh
set -eu
prefix=$1
destdir=$2
os=${3:-$(uname -s)}
# vmlabd runs the helpers as root, so a user who could write them could run
# code as root. Installed files belong to root. A staged install for a
# package (DESTDIR set) may run unprivileged; the package sets the owners.
case "$os" in
Linux) rootgroup=root ;;
*) rootgroup=wheel ;;
esac
if [ "$(id -u)" = 0 ]; then
	own="-o root -g $rootgroup"
elif [ -n "$destdir" ]; then
	own=""
else
	echo "install as root (sudo make install), or set DESTDIR to stage a package" >&2
	exit 1
fi
stage=$(mktemp -d "${TMPDIR:-/tmp}/vmlab-install.XXXXXX")
trap 'rm -rf "$stage"' EXIT HUP INT TERM
install $own -d "$destdir$prefix/bin" "$destdir$prefix/sbin" "$destdir$prefix/libexec" "$destdir$prefix/etc"
install $own -m 0555 bin/vmlab "$destdir$prefix/bin/"
install $own -m 0555 bin/vmlabd "$destdir$prefix/sbin/"
install $own -m 0555 bin/vmlab-supervise bin/vmlab-console "$destdir$prefix/libexec/"
# PREFIX is a filesystem path, never a sed expression.
escaped_prefix=$(printf '%s' "$prefix" | sed 's/[&|\\]/\\&/g')
sed "s|helper_root = \"/usr/local/libexec\"|helper_root = \"$escaped_prefix/libexec\"|" config/vmlab.toml.example > "$stage/vmlab.toml"
case "$os" in
FreeBSD)
	install $own -d "$destdir$prefix/etc/rc.d"
	sed "s|/usr/local|$escaped_prefix|g" rc.d/vmlabd > "$stage/vmlabd"
	install $own -m 0555 "$stage/vmlabd" "$destdir$prefix/etc/rc.d/"
	;;
Linux)
	install $own -d "$destdir$prefix/lib/systemd/system"
	sed "s|/usr/local|$escaped_prefix|g" systemd/vmlabd.service > "$stage/vmlabd.service"
	install $own -m 0444 "$stage/vmlabd.service" "$destdir$prefix/lib/systemd/system/"
	;;
*)
	echo "unsupported host OS $os" >&2
	exit 1
	;;
esac
install $own -d "$destdir$prefix/share/vmlab/guest/freebsd" "$destdir$prefix/share/vmlab/guest/linux"
install $own -m 0444 guest/freebsd/vmlab guest/freebsd/README.md "$destdir$prefix/share/vmlab/guest/freebsd/"
install $own -m 0444 guest/linux/README.md "$destdir$prefix/share/vmlab/guest/linux/"
# Agents' skill directories link to this copy (make install-skill), so each
# upgrade updates the skill they read. Replacing the directory drops files a
# release removed.
skill="$destdir$prefix/share/vmlab/skills/vmlab"
rm -rf "$skill"
install $own -d "$skill/agents" "$skill/references"
install $own -m 0444 skills/vmlab/SKILL.md "$skill/"
install $own -m 0444 skills/vmlab/agents/openai.yaml "$skill/agents/"
install $own -m 0444 skills/vmlab/references/*.md "$skill/references/"
install $own -m 0644 config/vmlab-squid-domains.txt "$destdir$prefix/etc/vmlab-squid-domains.txt.example"
if [ ! -e "$destdir$prefix/etc/vmlab-squid-domains.txt" ]; then
	install $own -m 0644 config/vmlab-squid-domains.txt "$destdir$prefix/etc/vmlab-squid-domains.txt"
fi
install $own -m 0640 "$stage/vmlab.toml" "$destdir$prefix/etc/vmlab.toml.example"
if [ ! -e "$destdir$prefix/etc/vmlab.toml" ]; then
	install $own -m 0640 "$stage/vmlab.toml" "$destdir$prefix/etc/vmlab.toml"
fi
# Report what restarting vmlabd will change: settings, upgrade steps and VMs
# (user guide 3.3). It reads the running vmlabd's state and changes nothing,
# and a configuration the new vmlabd rejects is reported, not fatal: the
# administrator fixes it before restarting.
if [ -z "$destdir" ]; then
	echo "Checking $prefix/etc/vmlab.toml against the installed vmlabd:"
	"$prefix/sbin/vmlabd" --check --config "$prefix/etc/vmlab.toml" ||
		echo "Fix the configuration before restarting vmlabd." >&2
fi
