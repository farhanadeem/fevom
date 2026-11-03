#!/bin/sh
set -eu

root=$(cd "$(dirname "$0")/.." && pwd -P)
spelled=$(cd "$(dirname "$0")/.." && pwd -L)
cargo=${CARGO:-$HOME/.cargo/bin/cargo}
die() {
	echo "build-vmm: $*" >&2
	exit 1
}

us=$(printf '\037')
flags=
remap() {
	case "$us$flags$us" in *"$us--remap-path-prefix=$1=$2$us"*) return ;; esac
	flags="$flags$us--remap-path-prefix=$1=$2"
}
home=${CARGO_HOME:-$HOME/.cargo}
remap "$home" /cargo
remap "$(cd "$home" 2>/dev/null && pwd -P || echo "$home")" /cargo
remap "$spelled" /fev
remap "$root" /fev
given=
set -f
for w in ${RUSTFLAGS:-}; do given="$given$us$w"; done
set +f
CARGO_ENCODED_RUSTFLAGS=$given$flags
CARGO_ENCODED_RUSTFLAGS=${CARGO_ENCODED_RUSTFLAGS#"$us"}
export CARGO_ENCODED_RUSTFLAGS
unset RUSTFLAGS

cd "$root/vmm"
case "${1:-}" in
--offline) "$cargo" build --release --quiet --offline -p fevvm 2>/dev/null || "$cargo" build --release --quiet -p fevvm ;;
"") "$cargo" build --release --quiet -p fevvm ;;
*)
	echo "usage: $0 [--offline]" >&2
	exit 2
	;;
esac
bin=$root/vmm/target/release/fevvm
out=$("$root/tools/sign-dev.sh" "$bin" 2>&1) || {
	printf '%s\n' "$out" >&2
	die "could not sign $bin"
}
"$root/tools/sign-dev.sh" --check-vmm "$bin" >/dev/null
