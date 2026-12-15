#!/usr/bin/env bash
# No network, root privileges, service creation or writes to system paths.
set -euo pipefail
umask 077
installer=$(realpath -e "$(dirname "$0")/install.sh")
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) echo 'unsupported test host' >&2; exit 1 ;;
esac
work=$(mktemp -d /tmp/cloudmove-stage.XXXXXXXX)
cleanup() {
  [[ $work == /tmp/cloudmove-stage.???????? && $(realpath -e -- "$work") == "$work" ]] || return
  rm -rf -- "$work"
}
trap cleanup EXIT
root=$work/root
mkdir "$root"
package() {
  local name=cloudmove_${1}_linux_${arch}.tar.gz
  printf 'dummy %s\n' "$1" > "$work/cloudmove"
  tar -czf "$work/$name" -C "$work" cloudmove
  (cd "$work" && sha256sum "$name") > "$work/SHA256SUMS"
}
stage() { bash "$installer" --stage "$root" --from "$work" "$1"; }
reject() { if stage "$1" >/dev/null 2>&1; then echo "unexpectedly accepted: $1" >&2; exit 1; fi; }
config=$root/etc/cloudmove/cloudmove.env
bin=$root/usr/local/bin/cloudmove
unit=$root/etc/systemd/system/cloudmove.service
data=$root/var/lib/cloudmove
package v1.0.0
reject v1.0.0-rc1
reject v1.0.0/../../bad
stage v1.0.0
[[ $(<"$bin") == 'dummy v1.0.0' && -x $bin && $(stat -c %a "$config") == 600 && $(stat -c %a "$data") == 700 ]]
[[ $(<"$unit") == *'User=cloudmove'* && $(<"$unit") == *'ProtectSystem=strict'* && $(<"$unit") == *'-data=/var/lib/cloudmove'* ]]
printf 'CUSTOM=yes\n' > "$config"
printf 'do not replace\n' > "$data/admin.key"
package v1.1.0
printf 'corrupted' >> "$work/cloudmove_v1.1.0_linux_${arch}.tar.gz"
reject v1.1.0
[[ $(<"$bin") == 'dummy v1.0.0' ]]
package v1.1.0
row=$(<"$work/SHA256SUMS")
printf '%s\n' "$row" >> "$work/SHA256SUMS"
reject v1.1.0
package v1.1.0
stage v1.1.0
[[ $(<"$bin") == 'dummy v1.1.0' && $(<"$config") == 'CUSTOM=yes' && $(<"$data/admin.key") == 'do not replace' ]]
root="$work/unsafe"
mkdir "$root"
ln -s "$work/root/etc" "$root/etc"
reject v1.1.0
printf '%s\n' 'Offline installer checks passed'
