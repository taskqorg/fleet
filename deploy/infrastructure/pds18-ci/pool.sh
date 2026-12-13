#!/usr/bin/env bash
# Run as root inside the guest: the warm runner pool (README, "Runner pool"). Idempotent; registers only missing slots.
#   pool.sh <slots>            e.g. pool.sh 4: slot 1 is user ci (fleet-pds18-kvm-1), slot n is user ci<n>
#   pool.sh --install-cache-timer   update cache maintenance with the provisioned runner services stopped
# A missing slot needs a registration token: feed one on stdin (gh api -X POST orgs/taskqorg/actions/runners/registration-token -q .token).
# Each slot is its own user, so one job's pkill, /dev/shm cleanup, HOME and ports-by-socket stay its own; the warm caches
# are one group-writable tree all slots share. Toolchains stay per slot (actions/tool-cache replaces a version's
# directory without a lock), and so does the pnpm store (pnpm hardlinks store files into node_modules and then chmods
# the bins, which only the file's owner may). Only new slots start; restart an existing idle slot's service to apply a changed .env.
set -euo pipefail
slots=${1:?slots}
source_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
cache=/srv/ci-cache
go_cache=$cache/go-build
mount_unit=$(systemd-escape --path --suffix=mount "$go_cache")
runner_prefix=actions.runner.taskqorg.fleet-pds18-kvm-
slot_user() {
  if [ "$1" = 1 ]; then printf 'ci\n'; else printf 'ci%s\n' "$1"; fi
}
write_runner_env() {
  local user=$1 dir=$2
  # Old workflow reruns keep their build cache in the runner's job temp tree.
  sudo -u "$user" tee "$dir/.env" >/dev/null <<ENV
LANG=C.UTF-8
GOCACHE=$dir/_work/_temp/go-build
FLEET_CI_SHARED_GOCACHE=$go_cache
GOMODCACHE=$cache/gomod
PLAYWRIGHT_BROWSERS_PATH=$cache/ms-playwright
ENV
}
configure_stopped_slots() {
  local file unit slot user home
  local -a slots_to_configure=()
  for file in /etc/systemd/system/"$runner_prefix"*.service; do
    [ -f "$file" ] || continue
    unit=${file##*/}
    slot=${unit#"$runner_prefix"} slot=${slot%.service}
    [[ "$slot" =~ ^[1-9][0-9]*$ ]] || continue
    if [ "$(systemctl show -p ActiveState --value "$unit")" != inactive ]; then
      echo "Stop $unit after its current job finishes before installing cache maintenance." >&2
      return 1
    fi
    slots_to_configure+=("$slot")
  done
  if pgrep -x Runner.Worker >/dev/null; then
    echo 'Wait for the remaining runner jobs to finish before installing cache maintenance.' >&2
    return 1
  fi
  for slot in "${slots_to_configure[@]}"; do
    user=$(slot_user "$slot")
    home=$(getent passwd "$user" | cut -d: -f6)
    write_runner_env "$user" "$home/actions-runner"
  done
}
install_cache_timer() {
  local mount_options
  # Bind the same directory on the same disk, with atime updates for all slot UIDs.
  cat > "/etc/systemd/system/$mount_unit" <<UNIT
[Unit]
Description=PDS18 shared Go build cache access timestamps

[Mount]
What=$go_cache
Where=$go_cache
Type=none
# nodiratime triggers the bind remount on Ubuntu 24.04 and avoids directory atime writes during scans.
Options=bind,strictatime,nodiratime

[Install]
WantedBy=local-fs.target
UNIT
  install -m 0755 "$source_dir/cache-space.py" /usr/local/sbin/fleet-ci-cache-space
  install -m 0644 "$source_dir"/fleet-ci-cache-prune.{service,timer} /etc/systemd/system/
  systemctl daemon-reload
  systemctl enable --now "$mount_unit"
  mount_options=$(findmnt --noheadings --output VFS-OPTIONS --mountpoint "$go_cache")
  case ",$mount_options," in
    *,relatime,*|*,noatime,*) echo "Access timestamps are not enabled on $go_cache." >&2; return 1 ;;
  esac
  sudo -u ci /usr/local/sbin/fleet-ci-cache-space guard "$go_cache"
  systemctl enable --now fleet-ci-cache-prune.timer
}
if [ "$slots" = --install-cache-timer ]; then
  configure_stopped_slots
  install_cache_timer
  exit 0
fi
if ! systemctl is-enabled --quiet fleet-ci-cache-prune.timer; then
  configure_stopped_slots
fi
version=2.338.2 sha=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
[ "$(busctl get-property org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager RemoveIPC)" = "b false" ]
getent group cipool >/dev/null || groupadd cipool
# The hosted image's Git (git-core PPA): Ubuntu's 2.43 lacks --no-lazy-fetch, which the executor passes.
git -C / --no-lazy-fetch version >/dev/null 2>&1 || { add-apt-repository -y ppa:git-core/ppa && NEEDRESTART_MODE=l apt-get install -y -q git; }
install -d -o root -g cipool -m 2775 "$cache" "$cache"/{go-build,gomod,ms-playwright}
# Group write through a default ACL, not the runners' umask: jobs keep umask 022, since the executor's tests (and its
# hardening) refuse group-writable files and directories of their own.
command -v setfacl >/dev/null || NEEDRESTART_MODE=l apt-get install -y -q acl
setfacl -R -m g:cipool:rwX -m d:g:cipool:rwX -m d:m::rwx "$cache"
# The pnpm store was shared once; each slot keeps its own now (below).
rm -rf "$cache/pnpm-store"
token= new=
for n in $(seq 1 "$slots"); do
  user=$(slot_user "$n")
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
  rm -f "/etc/systemd/system/$unit.d/pool.conf"
  # A slot whose service install did not complete (config.sh wrote .runner first) is installed here too.
  if [ ! -f "/etc/systemd/system/$unit" ]; then (cd "$dir" && ./svc.sh install "$user"); new="$new $name"; fi
  write_runner_env "$user" "$dir"
done
install_cache_timer
for name in $new; do systemctl restart "actions.runner.taskqorg.$name.service"; done
