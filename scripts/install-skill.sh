#!/bin/sh
# Links the vmlab skill in an agent's skills directory to the one make
# install puts under PREFIX/share, so each upgrade updates the skill agents
# read. Run it as the user whose agent reads the skill.
set -eu
skills=$1
prefix=$2
if [ -z "$skills" ]; then
	echo "set SKILLS_DIR, for example SKILLS_DIR=\$HOME/.claude/skills or \$HOME/.codex/skills" >&2
	exit 1
fi
source=$prefix/share/vmlab/skills/vmlab
if [ ! -f "$source/SKILL.md" ]; then
	echo "no skill in $source: install vmlab first (sudo make install)" >&2
	exit 1
fi
link=$skills/vmlab
# Earlier releases copied the skill here, and upgrades never updated the
# copy. Replace only a vmlab skill.
if [ -d "$link" ] && [ ! -L "$link" ]; then
	if ! grep -q '^name: vmlab$' "$link/SKILL.md" 2>/dev/null; then
		echo "$link is not a vmlab skill; move it aside and run make install-skill again" >&2
		exit 1
	fi
	rm -rf "$link"
fi
mkdir -p "$skills"
ln -sfn "$source" "$link"
echo "$link -> $source"
