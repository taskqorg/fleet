#!/usr/bin/env bash
# Run as root inside the guest from merged main. See README, Guest disk space.
#   pool.sh <slots>            e.g. pool.sh 4: slot 1 is user ci (fleet-pds18-kvm-1), slot n is user ci<n>
# A missing slot needs a registration token: feed one on stdin (gh api -X POST orgs/taskqorg/actions/runners/registration-token -q .token).
# Each slot is its own user, so one job's pkill, /dev/shm cleanup, HOME and ports-by-socket stay its own; the warm caches
# are one group-writable tree all slots share. Toolchains stay per slot (actions/tool-cache replaces a version's
# directory without a lock), and so does the pnpm store (pnpm hardlinks store files into node_modules and then chmods
# the bins, which only the file's owner may).
set -euo pipefail
slots=${1:?slots}
cache=/srv/ci-cache
state=/var/lib/fleet-ci-cache
ready=/etc/fleet-ci-cache/ready
source_dir=$(cd "$(dirname "$0")" && pwd)
unit_prefix=actions.runner.taskqorg.fleet-pds18-kvm-
[[ $EUID == 0 && $slots =~ ^[1-9][0-9]*$ ]]
exec 9>/run/lock/fleet-ci-cache-install
flock -x 9
version=2.338.2 sha=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
[ "$(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager RemoveIPC)" = "b false" ]
# Refuse to leave a registered slot out of the cutover.
existing=$(systemctl list-unit-files --no-legend "${unit_prefix}*.service")
while read -r unit _; do
  [ -n "$unit" ] || continue
  n=${unit#"$unit_prefix"}
  n=${n%.service}
  [[ $n =~ ^[1-9][0-9]*$ && $n -le $slots ]] || { echo "Unexpected runner unit $unit" >&2; exit 1; }
done <<< "$existing"
cgroups=()
units=()
for n in $(seq 1 "$slots"); do
  unit=$unit_prefix$n.service
  if [ -f "/etc/systemd/system/$unit" ]; then
    units+=("$unit")
    cgroup=$(systemctl show --property=ControlGroup --value "$unit")
    cgroups+=("${cgroup:-/system.slice/$unit}")
  fi
done

# Close the persistent startup and cleanup gates before changing any slot.
install -d -m 0755 /etc/fleet-ci-cache
rm -f "$ready"
for n in $(seq 1 "$slots"); do
  unit=$unit_prefix$n.service
  install -d -m 0755 "/etc/systemd/system/$unit.d"
  rm -f "/etc/systemd/system/$unit.d/pool.conf"
  cat > "/etc/systemd/system/$unit.d/go-cache.conf" <<UNIT
[Unit]
ConditionPathExists=$ready
RequiresMountsFor=$cache/go-build
UNIT
  # The stock service stops only its main process. Drain its whole cgroup
  # during cutover, then restore the stock stop behavior before reopening.
  cat > "/etc/systemd/system/$unit.d/go-cache-drain.conf" <<UNIT
[Service]
KillMode=control-group
UNIT
done
systemctl daemon-reload
if systemctl cat fleet-ci-cache-prune.timer >/dev/null 2>&1; then
  systemctl disable --now fleet-ci-cache-prune.timer
  systemctl stop fleet-ci-cache-prune.service
fi
if [ "${#units[@]}" -gt 0 ]; then systemctl stop "${units[@]}"; fi
for cgroup in "${cgroups[@]}"; do
  events=/sys/fs/cgroup$cgroup/cgroup.events
  if [ -e "$events" ] && ! grep -qx 'populated 0' "$events"; then
    echo "Runner cgroup still populated after stop: $cgroup" >&2
    exit 1
  fi
done
for n in $(seq 1 "$slots"); do
  user=ci; [ "$n" = 1 ] || user=ci$n
  if id "$user" >/dev/null 2>&1 && pgrep -u "$user" -x Runner.Worker >/dev/null; then
    echo "Runner $user still has a worker after stopping the pool. Cleanup remains fenced." >&2
    exit 1
  fi
  unit=$unit_prefix$n.service
  rm -f "/etc/systemd/system/$unit.d/go-cache-drain.conf"
done

getent group cipool >/dev/null || groupadd cipool
# The hosted image's Git (git-core PPA): Ubuntu's 2.43 lacks --no-lazy-fetch, which the executor passes.
git -C / --no-lazy-fetch version >/dev/null 2>&1 || { add-apt-repository -y ppa:git-core/ppa && NEEDRESTART_MODE=l apt-get install -y -q git; }
install -d -o root -g cipool -m 2775 "$cache" "$cache"/{go-build,gomod,ms-playwright}
# Group write through a default ACL, not the runners' umask: jobs keep umask 022, since the executor's tests (and its
# hardening) refuse group-writable files and directories of their own.
command -v setfacl >/dev/null || NEEDRESTART_MODE=l apt-get install -y -q acl
setfacl -R -m g:cipool:rwX -m d:g:cipool:rwX -m d:m::rwx "$cache"
install -d -o root -g root -m 0755 "$state"
install -d -o root -g cipool -m 3770 "$state/leases"
for lock in entry.lock cache.lock; do
  # Preserve the inodes across setup retries. Every helper opens these same locks.
  touch "$state/$lock"
  chmod 0644 "$state/$lock"
done
# Reserve the retry-state inode and its first block before the cache fills the filesystem.
if [ ! -s "$state/prune.state" ]; then
  printf '0' > "$state/prune.state"
  sync "$state/prune.state"
fi
# Reserved retry state for the other caches' prune, as for the Go cache.
for name in tool pnpm gomod playwright; do
  [ -s "$state/extra-$name.state" ] || { printf '0' > "$state/extra-$name.state"; sync "$state/extra-$name.state"; }
done
# The stopped slot cgroups are empty, so leases left by killed commands are stale.
find "$state/leases" -mindepth 1 -maxdepth 1 -type f -delete

mount_unit=$(systemd-escape --path --suffix=mount "$cache/go-build")
install -m 0644 "$source_dir/go-build.mount" "/etc/systemd/system/$mount_unit"
install -m 0644 "$source_dir"/fleet-ci-cache-prune.{service,timer} /etc/systemd/system/
install -m 0755 "$source_dir/go-cache.py" /usr/local/bin/fleet-ci-go-cache
# The guest trims daily instead of weekly so the host qcow2 follows real use.
install -d -m 0755 /etc/systemd/system/fstrim.timer.d
install -m 0644 "$source_dir/fstrim-daily.conf" /etc/systemd/system/fstrim.timer.d/daily.conf

token=
units=()
for n in $(seq 1 "$slots"); do
  user=ci; [ "$n" = 1 ] || user=ci$n
  id "$user" >/dev/null 2>&1 || useradd --create-home --shell /bin/bash "$user"
  usermod -aG cipool,docker "$user"
  home=$(getent passwd "$user" | cut -d: -f6) dir=$home/actions-runner name=fleet-pds18-kvm-$n
  if [ ! -f "$dir/.runner" ]; then
    [ -n "$token" ] || read -r token
    [ -n "$token" ]
    if [ ! -x "$dir/config.sh" ]; then
      tgz=/var/cache/actions-runner-linux-x64-$version.tar.gz
      [ -f "$tgz" ] || curl -fsSL -o "$tgz" "https://github.com/actions/runner/releases/download/v$version/actions-runner-linux-x64-$version.tar.gz"
      echo "$sha  $tgz" | sha256sum --check --quiet
      install -d -o "$user" -g "$user" "$dir"
      sudo -u "$user" tar -xzf "$tgz" -C "$dir"
    fi
    (cd "$dir" && ACTIONS_RUNNER_INPUT_TOKEN=$token sudo -u "$user" --preserve-env=ACTIONS_RUNNER_INPUT_TOKEN ./config.sh --unattended \
      --url https://github.com/taskqorg --runnergroup fleet-pds18-trusted-main --name "$name" --labels fleet-pds18 --work _work)
  fi
  unit=actions.runner.taskqorg.$name.service
  units+=("$unit")
  # A slot whose service install did not complete (config.sh wrote .runner first) is installed here too.
  if [ ! -f "/etc/systemd/system/$unit" ]; then (cd "$dir" && ./svc.sh install "$user"); fi
  # Legacy workflows inherit the private cache in the runner-cleaned temporary directory.
  cat > "$dir/.env" <<ENV
LANG=C.UTF-8
GOCACHE=$dir/_work/_temp/go-build
GOMODCACHE=$cache/gomod
PLAYWRIGHT_BROWSERS_PATH=$cache/ms-playwright
ENV
  chown "$user:$user" "$dir/.env"
  grep -Fxq "GOCACHE=$dir/_work/_temp/go-build" "$dir/.env"
done
systemctl daemon-reload
systemctl enable "$mount_unit"
# Reapply the mount options if a previous setup mounted the path before failing.
systemctl restart "$mount_unit"
/usr/local/bin/fleet-ci-go-cache check
# Publish readiness after every slot and the mount are configured. If interrupted
# after this point, all legacy jobs already inherit their private cache.
install -m 0644 /dev/null "$ready"
systemctl daemon-reload
systemctl enable --now fstrim.timer fleet-ci-cache-prune.timer
systemctl is-active fleet-ci-cache-prune.timer
systemctl start "${units[@]}"
for unit in "${units[@]}"; do systemctl is-active "$unit"; done
