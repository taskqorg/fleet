#!/bin/sh
# Stage the portable PyYAML source and bind its launcher to this release's Python pin.
# Usage: sh deploy/stage-python-yaml.sh <target> <release-stage>
set -eu
target=$1 stage=$2
python=$(node -e '
  const pins = require("./config/tool-pins.json");
  const pin = pins.enabled && pins.targets[process.argv[1]]?.python;
  if (pin) console.log(`tools/python/${pin.sha256}/${pin.entry}`);
' "$target")
[ -n "$python" ] || exit 0

version=6.0.3
url=https://files.pythonhosted.org/packages/05/8e/961c0007c59b8dd7729d542c61a4d537767a59645b82a0b521206e1e25c2/pyyaml-6.0.3.tar.gz
sha256=d76623373421df22fb4cf8817020cbb7ef15c725b9d5e45f17e189bfc384190f
archive=$(mktemp)
trap 'rm -f "$archive"' EXIT
curl -fsSL "$url" -o "$archive"
printf '%s  %s\n' "$sha256" "$archive" | shasum -a 256 -c -

dir="$stage/deploy/python-yaml"
mkdir -p "$dir/bin"
# Ship only the pure-Python package and its license. No build backend or native extension runs.
tar -xzf "$archive" -C "$dir" --strip-components=1 "pyyaml-$version/lib/yaml" "pyyaml-$version/LICENSE"
{
  cat <<'EOF'
#!/bin/sh
set -eu
dir=$(CDPATH='' cd -P "${0%/*}/.." && pwd)
unset PYTHONHOME
EOF
  printf 'PYTHONPATH="$dir/lib" PYTHONNOUSERSITE=1 exec "$dir/../../../%s" -B "$@"\n' "$python"
} > "$dir/bin/fleet-python-yaml"
chmod 755 "$dir/bin/fleet-python-yaml"
