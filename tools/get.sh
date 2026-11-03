#!/bin/sh
set -eu

main() {
	version=@VERSION@
	sha256=@SHA256@
	url=https://github.com/@REPO@/releases/download/v$version/Fevom-v$version.dmg
	apps=/Applications
	dest=$apps/Fevom.app

	[ "$(uname -s)" = Darwin ] || die "Fevom runs on macOS"
	[ "$(uname -m)" = arm64 ] || die "Fevom needs a Mac with Apple silicon"
	major=$(sw_vers -productVersion | cut -d. -f1)
	[ "$major" -ge 26 ] || die "Fevom needs macOS 26 or later; this Mac has $(sw_vers -productVersion)"
	[ "$(id -u)" != 0 ] || die "run this as yourself, without sudo"
	if pgrep -xq -U "$(id -u)" Fevom; then
		die "Fevom is running: update it from its menu (Check for Updates), or quit it and run this again"
	fi
	[ -w "$apps" ] || die "cannot write to $apps: install Fevom as an administrator"

	tmp=$(mktemp -d)
	mnt=$tmp/mnt
	new=$apps/.Fevom.app.new.$$
	old=$apps/.Fevom.app.old.$$
	trap cleanup EXIT

	say "Downloading Fevom $version..."
	curl -fL --progress-bar -o "$tmp/Fevom.dmg" "$url" || die "could not download $url"
	[ "$(shasum -a 256 "$tmp/Fevom.dmg" | cut -d' ' -f1)" = "$sha256" ] ||
		die "the download is not the release's disk image (its SHA-256 does not match)"

	mkdir -p "$mnt"
	hdiutil attach -quiet -readonly -nobrowse -mountpoint "$mnt" "$tmp/Fevom.dmg" || die "could not open the disk image"
	[ -d "$mnt/Fevom.app" ] || die "the disk image has no Fevom.app"
	codesign --verify --deep --strict "$mnt/Fevom.app" 2>/dev/null || die "the disk image's Fevom.app does not verify"
	ditto "$mnt/Fevom.app" "$new" || die "could not copy Fevom.app to $apps"
	codesign --verify --deep --strict "$new" 2>/dev/null || die "the copy of Fevom.app in $apps does not verify"
	if [ -e "$dest" ]; then
		say "Replacing $dest..."
		! pgrep -xq -U "$(id -u)" fevd ||
			say "fev is running: the new Fevom replaces it when it opens, restarting your containers and machines"
		mv "$dest" "$old" || die "could not move the old $dest aside"
		if ! mv "$new" "$dest"; then
			mv "$old" "$dest" || :
			die "could not put the new Fevom.app in place; the old one is back"
		fi
		rm -rf "$old" 2>/dev/null || say "the old Fevom.app is left at $old: remove it when you can"
	else
		mv "$new" "$dest" || die "could not put Fevom.app in $apps"
	fi

	say "Installed Fevom $version in $apps. Opening it..."
	open "$dest"
}

say() { printf '%s\n' "$*"; }
die() {
	printf 'Fevom: %s\n' "$*" >&2
	exit 1
}
cleanup() {
	[ ! -d "${mnt:-}" ] || hdiutil detach -quiet "$mnt" 2>/dev/null || :
	[ -z "${new:-}" ] || rm -rf "$new"
	rm -rf "$tmp"
}

main "$@"
