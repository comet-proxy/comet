#!/bin/sh
# changelog-section.sh: print the release notes of one version from CHANGELOG.md.
#
#   scripts/changelog-section.sh v0.8.1 [CHANGELOG.md]
#
# Prints the text between the version's heading (`## [0.8.1] - 2026-12-10`)
# and the next `## ` heading, or the link-reference definitions at the bottom
# of the file (`[0.8.1]: https://...`), without leading and trailing blank
# lines. When the file has a compare link for the version, a
# `**Full Changelog**: <link>` line follows. Exits 1 with a message on stderr
# when the file has no section for the version or the section is empty.
# The release workflow (.github/workflows/release.yml) uses it for the body
# of a GitHub release.
set -eu

if [ $# -lt 1 ] || [ $# -gt 2 ]; then
  echo "usage: $0 TAG [CHANGELOG.md]" >&2
  exit 2
fi
tag=$1
file=${2:-CHANGELOG.md}
ver=${tag#v}
if [ ! -r "$file" ]; then
  echo "changelog-section: cannot read $file" >&2
  exit 1
fi

# exit status: 0 printed, 3 no heading, 4 heading but nothing under it
rc=0
awk -v ver="$ver" '
  BEGIN { head = "## [" ver "]"; state = 0 }
  state == 0 {
    if (index($0, head) == 1) {
      rest = substr($0, length(head) + 1)
      if (rest == "" || rest ~ /^[ \t]/) state = 1
    }
    next
  }
  state == 1 && (/^## / || /^\[[^]]+\]:[ \t]/) { state = 2; exit }
  state == 1 {
    if ($0 ~ /^[ \t]*$/) { blank++; next }
    if (printed) for (; blank > 0; blank--) print ""
    blank = 0
    print
    printed = 1
  }
  END {
    if (state == 0) exit 3
    if (!printed) exit 4
  }
' "$file" || rc=$?
case $rc in
0) ;;
3)
  echo "changelog-section: $file has no section for $tag: add a heading \"## [$ver] - YYYY-MM-DD\" with the release notes" >&2
  exit 1
  ;;
4)
  echo "changelog-section: the section \"## [$ver]\" of $file is empty: write the release notes under it" >&2
  exit 1
  ;;
*) exit "$rc" ;;
esac

# the compare link from the reference definitions, if there is one
link=$(awk -v ver="$ver" '
  index($0, "[" ver "]:") == 1 {
    url = substr($0, length(ver) + 4)
    sub(/^[ \t]+/, "", url)
    sub(/[ \t]+$/, "", url)
    if (url ~ /^https:\/\/[^ \t]*\/compare\//) { print url; exit }
  }
' "$file")
if [ -n "$link" ]; then
  printf '\n**Full Changelog**: %s\n' "$link"
fi
