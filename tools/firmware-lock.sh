#!/bin/sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
lock=$root/guest/usb/firmware.lock
names=$root/kernel/out/firmware
[ -f "$names" ] || {
	echo "firmware-lock: no $names: run kernel/build.sh first" >&2
	exit 1
}
tag=${1:-$(sed -n 's/^url .*?h=//p' "$lock" 2>/dev/null)}
[ -n "$tag" ] || {
	echo "usage: tools/firmware-lock.sh TAG (a linux-firmware tag, such as 20260916)" >&2
	exit 2
}
base=https://git.kernel.org/pub/scm/linux/kernel/git/firmware/linux-firmware.git/plain
tmp=$(mktemp -d)
trap 'rm -rf "${tmp:?}"' EXIT

curl -fsS --retry 3 -o "$tmp/WHENCE" "$base/WHENCE?h=$tag"
sed -n 's/^Link: *\([^ ]*\) *-> *\([^ ]*\).*/\1 \2/p' "$tmp/WHENCE" >"$tmp/links"

resolve() {
	_n=$1
	_i=0
	while _t=$(awk -v n="$_n" '$1 == n { print $2; exit }' "$tmp/links") && [ -n "$_t" ] && [ $_i -lt 8 ]; do
		case "$_n" in */*) _t=$(dirname "$_n")/$_t ;; esac
		_n=$(echo "$_t" | awk -F/ '{ n = 0; for (i = 1; i <= NF; i++) { if ($i == "..") n--; else if ($i != "." && $i != "") p[++n] = $i } s = p[1]; for (i = 2; i <= n; i++) s = s "/" p[i]; print s }')
		_i=$((_i + 1))
	done
	echo "$_n"
}

{
	echo "# linux-firmware at $tag: the files fev's kernel's drivers name"
	echo "# (kernel/out/firmware), written by tools/firmware-lock.sh. A line a file,"
	echo "# \"firmware SHA256 SIZE NAME [UPSTREAM]\", UPSTREAM where linux-firmware"
	echo "# keeps it when NAME is a link; \"missing NAME\" for a name it lacks."
	echo "url $base/%s?h=$tag"
	while read -r name; do
		[ -n "$name" ] || continue
		from=$(resolve "$name")
		if curl -fsS --retry 3 -o "$tmp/f" "$base/$from?h=$tag" 2>/dev/null; then
			sum=$(shasum -a 256 "$tmp/f" | cut -d' ' -f1)
			size=$(wc -c <"$tmp/f" | tr -d ' ')
			if [ "$from" = "$name" ]; then
				echo "firmware $sum $size $name"
			else
				echo "firmware $sum $size $name $from"
			fi
		else
			echo "missing $name"
		fi
	done <"$names"
} >"$tmp/lock"
mv "$tmp/lock" "$lock"
echo "firmware-lock: $(grep -c '^firmware ' "$lock") files pinned, $(grep -c '^missing ' "$lock" || true) missing, at $tag"
