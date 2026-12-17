#!/usr/bin/env bash
# Install/upgrade a verified Linux release. --stage is an offline packaging
# mode: it writes only to a private staging tree and never touches systemd.
set -euo pipefail
umask 077
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
unset TAR_OPTIONS
fail() { printf 'CloudMove: %s\n' "$*" >&2; exit 1; }
usage() {
  printf '%s\n' 'sudo bash scripts/install.sh [vX.Y.Z] [--from RELEASE_DIR]' \
    'bash scripts/install.sh vX.Y.Z --from RELEASE_DIR --stage PRIVATE_DIR'
}
version= source_dir= root=
while (($#)); do
  case $1 in
    -h|--help) usage; exit 0 ;;
    --from) source_dir=${2:?missing release directory}; shift 2 ;;
    --stage) root=${2:?missing staging directory}; shift 2 ;;
    v*) [[ -z $version ]] || fail 'only one tag allowed'; version=$1; shift ;;
    *) usage >&2; exit 1 ;;
  esac
done
[[ $(uname -s) == Linux ]] || fail 'Linux required'
case $(uname -m) in
  amd64|x86_64) arch=amd64 ;;
  arm64|aarch64) arch=arm64 ;;
  *) fail 'unsupported architecture' ;;
esac
if [[ -n $root ]]; then
  [[ -n $source_dir && -d $root && ! -L $root ]] || fail 'staging requires --from and an existing private directory'
  root=$(realpath -e -- "$root")
  [[ $root != / && $(stat -c '%u:%a' -- "$root") == "$EUID:700" ]] || fail 'unsafe staging directory'
else
  [[ $EUID == 0 && -d /run/systemd/system ]] || fail 'requires root and a running systemd'
  for cmd in systemctl getent useradd; do command -v "$cmd" >/dev/null || fail "missing $cmd"; done
fi
repo=https://github.com/holll/cloudmove/releases
fetch() { curl -q --proto '=https' --proto-redir '=https' --connect-timeout 15 --max-time 300 -fsSL "$@"; }
if [[ -z $version ]]; then
  [[ -z $source_dir ]] || fail 'provide an explicit tag for offline installation'
  latest=$(fetch -w '%{url_effective}' -o /dev/null "$repo/latest")
  version=${latest#"$repo/tag/"}
fi
[[ $version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || fail 'expected stable tag vX.Y.Z'
archive=cloudmove_${version}_linux_${arch}.tar.gz
work=$(mktemp -d /tmp/cloudmove-install.XXXXXXXX)
cleanup() {
  [[ $work == /tmp/cloudmove-install.???????? && $(realpath -e -- "$work") == "$work" ]] || return
  rm -f -- "$work/$archive" "$work/SHA256SUMS" "$work/cloudmove" "$work/unit" "$work/env"
  rmdir -- "$work"
}
trap cleanup EXIT
for file in "$archive" SHA256SUMS; do
  if [[ -n $source_dir ]]; then
    [[ -f $source_dir/$file ]] || fail "missing $file"
    cp -- "$source_dir/$file" "$work/$file"
  else
    fetch -o "$work/$file" "$repo/download/$version/$file"
  fi
done
# Never let a remote manifest name other files on the local machine.
expected=$(awk -v name="$archive" 'NF == 2 && $2 == name {print $1}' "$work/SHA256SUMS")
[[ $expected =~ ^[[:xdigit:]]{64}$ ]] || fail 'expected exactly one matching checksum'
actual=$(sha256sum "$work/$archive")
[[ ${actual%% *} == "${expected,,}" ]] || fail 'SHA256 mismatch; installation unchanged'
# Extract only the regular binary via stdout; never unpack arbitrary paths.
[[ $(tar -tzf "$work/$archive" -- cloudmove) == cloudmove ]] || fail 'bad archive layout'
tar -xOzf "$work/$archive" -- cloudmove > "$work/cloudmove"
[[ -s $work/cloudmove ]] || fail 'empty executable'
cat > "$work/env" <<'ENV'
CLOUDMOVE_HOST=127.0.0.1
CLOUDMOVE_PORT=8787
CLOUDMOVE_LOCAL=
CLOUDMOVE_MIN_FREE_MIB=256
CLOUDMOVE_RESUME_FREE_MIB=512
# CLOUDMOVE_PIKPAK_PROXY=http://127.0.0.1:7890
# CLOUDMOVE_115_PROXY=direct
# CLOUDMOVE_BAIDU_PROXY=direct
# CLOUDMOVE_MEOW=
# CLOUDMOVE_NOTIFY_SCRIPT=/usr/local/libexec/cloudmove-notify
ENV
cat > "$work/unit" <<'UNIT'
[Unit]
Description=CloudMove personal file transfers
After=network-online.target
Wants=network-online.target

[Service]
Type=exec
User=cloudmove
Group=cloudmove
UMask=0077
Environment=CLOUDMOVE_HOST=127.0.0.1 CLOUDMOVE_PORT=8787 CLOUDMOVE_LOCAL=
EnvironmentFile=/etc/cloudmove/cloudmove.env
WorkingDirectory=/var/lib/cloudmove
ExecStart=/usr/local/bin/cloudmove serve -data=/var/lib/cloudmove -host=${CLOUDMOVE_HOST} -port=${CLOUDMOVE_PORT} -local=${CLOUDMOVE_LOCAL}
Restart=on-failure
RestartSec=10
TimeoutStopSec=45
NoNewPrivileges=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictSUIDSGID=yes
CapabilityBoundingSet=
ReadWritePaths=/var/lib/cloudmove

[Install]
WantedBy=multi-user.target
UNIT

binary=$root/usr/local/bin/cloudmove
config=$root/etc/cloudmove/cloudmove.env
unit=$root/etc/systemd/system/cloudmove.service
data=$root/var/lib/cloudmove
# Existing directories must not redirect root writes via links. Leave operator
# files alone and only update the unit and executable on subsequent runs.
for dir in /usr /usr/local /usr/local/bin /etc /etc/cloudmove /etc/systemd /etc/systemd/system /var /var/lib; do
  [[ ! -L $root$dir ]] || fail "symlink in install path: $dir"
  if [[ ! -d $root$dir ]]; then install -d -m 0755 "$root$dir"; fi
  [[ $(stat -c %u -- "$root$dir") == "$EUID" ]] || fail "unexpected directory owner: $dir"
  mode=$(stat -c %a -- "$root$dir")
  (( (8#$mode & 0022) == 0 )) || fail "group/world-writable install path: $dir"
done
for file in "$binary" "$config" "$unit" "$data"; do [[ ! -L $file ]] || fail 'refusing symlink'; done
if [[ -e $config ]]; then
  [[ -f $config && $(stat -c '%u:%a' -- "$config") == "$EUID:600" ]] || fail 'config must be owner-only (0600)'
fi
owner=$EUID
if [[ -z $root ]]; then
  if ! getent passwd cloudmove >/dev/null; then
    [[ ! -e $data ]] || fail 'data directory already exists without service user'
    useradd --system --user-group --no-create-home --home-dir /var/lib/cloudmove --shell /usr/sbin/nologin cloudmove
  fi
  owner=$(id -u cloudmove)
  [[ $owner != 0 && $(id -gn cloudmove) == cloudmove && $(getent passwd cloudmove | cut -d: -f6,7) == /var/lib/cloudmove:/usr/sbin/nologin ]] || fail 'conflicting service account'
fi
if [[ ! -e $data ]]; then
  if [[ -z $root ]]; then install -d -m 0700 -o cloudmove -g cloudmove "$data"; else install -d -m 0700 "$data"; fi
fi
[[ -d $data && $(stat -c '%u:%a' -- "$data") == "$owner:700" ]] || fail 'check data directory owner and mode (0700)'
if [[ ! -e $config ]]; then install -m 0600 "$work/env" "$config"; fi
replace() {
  local dst=$2 tmp
  [[ ! -e $dst || -f $dst ]] || fail 'unexpected install target'
  tmp=$(mktemp "${dst}.XXXXXXXX")
  install -m "$3" "$1" "$tmp"
  [[ $(realpath -e -- "$tmp") == "$dst".???????? && $(realpath -m -- "$dst") == "$dst" ]] || fail 'unexpected path'
  mv -fT -- "$tmp" "$dst"
}
replace "$work/cloudmove" "$binary" 0755
replace "$work/unit" "$unit" 0644
if [[ -n $root ]]; then printf 'Staged CloudMove %s (%s)\n' "$version" "$arch"; exit 0; fi
systemctl daemon-reload
systemctl enable cloudmove.service
systemctl restart cloudmove.service
systemctl is-active --quiet cloudmove.service
printf 'CloudMove %s (%s) installed. Check: systemctl status cloudmove.service\n' "$version" "$arch"
printf 'Read admin key locally: sudo -u cloudmove /usr/local/bin/cloudmove key -data /var/lib/cloudmove\n'
