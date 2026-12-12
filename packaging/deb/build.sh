#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 022

if [[ $# != 4 ]]; then
    echo 'Usage: bash packaging/deb/build.sh VERSION {amd64|arm64} BINARY_DIRECTORY OUTPUT_DIRECTORY' >&2
    exit 2
fi
version=$1
arch=$2
if [[ ! $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]]; then
    echo 'Expected a numeric MAJOR.MINOR.PATCH release version.' >&2
    exit 2
fi
case "$arch" in
    amd64) machine='Advanced Micro Devices X86-64' ;;
    arm64) machine=AArch64 ;;
    *) echo "Unsupported architecture: $arch" >&2; exit 2 ;;
esac

root=$(cd "$(dirname "$0")/../.." && pwd)
bins=$(realpath -e "$3")
mkdir -p "$4"
output=$(realpath -e "$4")
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
pkg=debian/netlab
install -d "$pkg"/{etc/netlab,usr/bin,usr/lib/systemd/system,usr/share/netlab/examples,usr/share/doc/netlab}
for name in netlab-agent netlab-web netlabctl; do
    if [[ $(readelf -h "$bins/$name" | awk -F: '/Machine:/{sub(/^[ ]+/,"",$2);print $2}') != "$machine" ]]; then
        echo "$name is not a Linux $arch binary" >&2
        exit 1
    fi
    install -m 0755 "$bins/$name" "$pkg/usr/bin/$name"
done
for unit in netlab-agent netlab-web; do
    sed 's|^ExecStart=/usr/local/bin/|ExecStart=/usr/bin/|' \
        "$root/deploy/systemd/$unit.service" > "$pkg/usr/lib/systemd/system/$unit.service"
done
install -m 0644 "$root"/deploy/systemd/netlab-agent-{control,flow}.conf "$pkg/usr/share/netlab/examples/"
sed 's|/usr/local/bin/netlab-agent|/usr/bin/netlab-agent|g' "$root/deploy/apparmor/netlab-agent" \
    > "$pkg/usr/share/netlab/examples/netlab-agent.apparmor"
install -m 0644 "$root/configs/netlab.example.yaml" "$pkg/usr/share/netlab/"
install -m 0644 "$root/docs/operations.md" "$pkg/usr/share/doc/netlab/"
install -m 0644 "$root/LICENSE" "$pkg/usr/share/doc/netlab/copyright"

install -m 0644 "$root/packaging/deb/control" debian/control
install -m 0755 "$root"/packaging/deb/{postinst,postrm} debian/
cat > debian/changelog <<EOF
netlab ($version) unstable; urgency=medium

  * Package upstream release $version.

 -- NetLab project <koki0423@users.noreply.github.com>  $(date -Ru)
EOF
export DEB_HOST_ARCH="$arch"
dh_installsystemd
dh_installdeb
dh_gencontrol -- -DArchitecture="$arch"
dpkg-deb --root-owner-group --build "$pkg" "$work/netlab.deb"
mv -- "$work/netlab.deb" "$output/netlab_${version}_${arch}.deb"
