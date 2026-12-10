#!/bin/sh
# Downloads restic's release binary and checks it: SHA256SUMS must carry a
# signature of restic's release key, kept next to this script, and the
# binary its checksum. A changed release or a changed download fails.
# Usage: scripts/install-restic.sh VERSION ARCH DEST
#   VERSION  such as 0.19.1
#   ARCH     as in restic's file names: amd64, arm64, arm (armv7)...
#   DEST     where to write the binary
set -eu

version=$1
arch=$2
dest=$3
key=$(cd "$(dirname "$0")" && pwd)/restic-release-key.asc
fingerprint=CF8F18F2844575973F79D4E191A6868BD3F7A907
file="restic_${version}_linux_${arch}.bz2"
base="https://github.com/restic/restic/releases/download/v${version}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
for f in "$file" SHA256SUMS SHA256SUMS.asc; do
	curl -fsSL -o "$work/$f" "$base/$f"
done

export GNUPGHOME="$work/gnupg"
mkdir -m 700 "$GNUPGHOME"
gpg --batch --quiet --import "$key" 2>/dev/null
if ! gpg --batch --status-fd 1 --verify "$work/SHA256SUMS.asc" "$work/SHA256SUMS" 2>/dev/null |
	grep -Eq "^\[GNUPG:\] VALIDSIG .* ${fingerprint}\$"; then
	echo "install-restic: SHA256SUMS of restic $version is not signed by restic's release key" >&2
	exit 1
fi
(cd "$work" && grep " $file\$" SHA256SUMS | sha256sum -c -) >/dev/null

bunzip2 -c "$work/$file" > "$dest"
chmod 755 "$dest"
echo "restic $version ($arch): signature and checksum verified, installed to $dest"
