#!/usr/bin/env bash
# Build standalone Handcium installers from committed or pinned public inputs only.
set -euo pipefail

ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)
HANDCIUM_COMMIT=5ca35a51f2259b58b8b36771223174925faa0239
TUNNEL_VERSION=v0.0.23
TUNNEL_BASE=https://github.com/openai/tunnel-client/releases/download/$TUNNEL_VERSION
DEFAULT_TARGETS=(
  linux/amd64 linux/arm64
  darwin/arm64
  windows/amd64 windows/arm64
  darwin/amd64
)

# Official values from $TUNNEL_BASE/SHA256SUMS.txt. These are the supported
# client archives, which contain tunnel-client, cloudflared, and both licenses.
archive_sha256() {
  case "$1" in
    linux/amd64)   printf '%s\n' efec9415c4a565f569d93cb535782428bf53d0ec9566afbb80a352e8525c192f ;;
    linux/arm64)   printf '%s\n' eb2613d8d6dbcfdb6ed1babf9e7cedb031a4294e9ebddeead74b59621a06787a ;;
    darwin/amd64)  printf '%s\n' 26de56db159b428c583e29ddeaf5fdce29847c42bf9cd3b2e05c33ff9fdf11ee ;;
    darwin/arm64)  printf '%s\n' 945de1baef2786169f61ea487e6ba5d97ceaa675fa4d4be6f96908eba70232e7 ;;
    windows/amd64) printf '%s\n' 9a6916c05318ec1eca4caeb2b1706e6f888560476633784aa93b887519bc5e36 ;;
    windows/arm64) printf '%s\n' 29e8c117560d0ec4b81c0ae4ce99d9469a4070a6c842ce18af8f46a0c7270ba1 ;;
    *) return 1 ;;
  esac
}

usage() {
  cat <<'EOF'
Usage: scripts/package-installer.sh [GOOS/GOARCH ...]

Build Linux amd64 first by default, then the other five supported targets.
Artifacts are written to dist/ by default. Set HANDCIUM_INSTALLER_DIST to
select a different output folder. The embedded package used for the host Linux
build is restored to cmd/handcium-install/payload/package.zip afterwards.
EOF
}

if [[ ${1:-} == -h || ${1:-} == --help ]]; then
  usage
  exit 0
fi
if (($#)); then
  TARGETS=("$@")
else
  TARGETS=("${DEFAULT_TARGETS[@]}")
fi
for target in "${TARGETS[@]}"; do
  if ! archive_sha256 "$target" >/dev/null; then
    printf 'unsupported target (want %s): %s\n' "${DEFAULT_TARGETS[*]}" "$target" >&2
    exit 2
  fi
done

for tool in bash curl git go python3 tar; do
  command -v "$tool" >/dev/null || {
    printf 'required build tool not found: %s\n' "$tool" >&2
    exit 1
  }
done
if command -v sha256sum >/dev/null; then
  checksum() { sha256sum "$@"; }
elif command -v shasum >/dev/null; then
  checksum() { shasum -a 256 "$@"; }
else
  printf 'required SHA-256 tool not found (sha256sum or shasum)\n' >&2
  exit 1
fi

DIST=${HANDCIUM_INSTALLER_DIST:-$ROOT/dist}
PAYLOAD=$ROOT/cmd/handcium-install/payload/package.zip
SCRATCH=$(mktemp -d "${TMPDIR:-/tmp}/handcium-installer.XXXXXXXX")
unset CURL_HOME NETRC
cleanup() {
  local status=$?
  # The Go module cache deliberately marks its files read-only.
  chmod -R u+rwX -- "$SCRATCH" 2>/dev/null || true
  rm -rf -- "$SCRATCH"
  return "$status"
}
trap cleanup EXIT HUP INT TERM
mkdir -p "$SCRATCH"/{build,cache,downloads,source,tmp} "$DIST" "$(dirname "$PAYLOAD")"

# curl -q avoids local curl configuration. All URLs below are immutable public
# GitHub commit/tag downloads; no credential helper or release API is involved.
fetch() {
  local url=$1 output=$2
  curl -q --fail --silent --show-error --location \
    --proto '=https' --tlsv1.2 --max-time 300 --retry 3 --retry-delay 2 \
    --netrc-file /dev/null --output "$output" "$url"
}

# Build only tracked files at HEAD, rather than an arbitrary working directory.
HARNESS_COMMIT=$(git -C "$ROOT" rev-parse HEAD)
git -C "$ROOT" archive --format=tar --output="$SCRATCH/source/harness.tar" HEAD
mkdir "$SCRATCH/source/harness"
tar -xf "$SCRATCH/source/harness.tar" -C "$SCRATCH/source/harness"
HANDCIUM_URL=https://github.com/jayptl-me/handcium/archive/$HANDCIUM_COMMIT.tar.gz
fetch "$HANDCIUM_URL" "$SCRATCH/downloads/handcium.tar.gz"
tar -xzf "$SCRATCH/downloads/handcium.tar.gz" -C "$SCRATCH/source"
mv "$SCRATCH/source/handcium-$HANDCIUM_COMMIT" "$SCRATCH/source/handcium"

# Isolate all transient Go state and prevent local Go env files, private module
# rules, VCS metadata, or host environment flags from influencing an artifact.
export GOENV=off GOWORK=off GOFLAGS= CGO_ENABLED=0 GOTOOLCHAIN=local
# An explicitly supplied cache is owned by the caller and can share verified
# public module downloads with the pre-build tests and later package runs.
# By default everything stays under, and is removed with, this run's scratch.
PACKAGING_CACHE=${HANDCIUM_PACKAGING_CACHE:-$SCRATCH/cache}
export GOPATH="$PACKAGING_CACHE/gopath" GOMODCACHE="$PACKAGING_CACHE/gopath/pkg/mod"
export GOCACHE="$PACKAGING_CACHE/go-build" GOTMPDIR="$SCRATCH/tmp" GOTERM=off
export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
export GOPRIVATE= GONOPROXY= GONOSUMDB= GOTELEMETRY=off

go_build() {
  local source=$1 package=$2 goos=$3 goarch=$4 output=$5
  (cd "$source" && GOOS="$goos" GOARCH="$goarch" \
    go build -p=2 -buildvcs=false -trimpath -ldflags='-s -w -buildid=' \
    -o "$output" "$package")
}

# zip_tree writes files only (directory entries are intentionally unsupported
# by the installer's extractor), fixed timestamps, uid/gid zero, and safe modes.
zip_tree() {
  local source=$1 output=$2 prefix=${3:-}
  python3 - "$source" "$output" "$prefix" <<'PY'
import os
from pathlib import Path, PurePosixPath
import stat
import sys
import zipfile

root, output, prefix = Path(sys.argv[1]), Path(sys.argv[2]), sys.argv[3]
files = sorted(p for p in root.rglob('*') if not p.is_dir())
if not files:
    raise SystemExit('refusing to zip an empty tree')
with zipfile.ZipFile(output, 'w', zipfile.ZIP_DEFLATED, compresslevel=9) as z:
    for path in files:
        if not path.is_file() or path.is_symlink():
            raise SystemExit(f'unsupported package entry: {path}')
        name = path.relative_to(root).as_posix()
        if prefix:
            name = prefix.rstrip('/') + '/' + name
        parts = PurePosixPath(name).parts
        base = parts[-1].lower()
        if (name.startswith('/') or '\\' in name or '..' in parts or
                any(x in base for x in ('token', 'secret', 'credential')) or
                base == '.env' or base.startswith('.env.')):
            raise SystemExit(f'unsafe or private package entry: {name}')
        info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
        mode = 0o700 if '/bin/' in '/' + name or '/Contents/MacOS/' in '/' + name else 0o600
        info.external_attr = (stat.S_IFREG | mode) << 16
        info.create_system = 3
        info.compress_type = zipfile.ZIP_DEFLATED
        z.writestr(info, path.read_bytes(), compress_type=zipfile.ZIP_DEFLATED, compresslevel=9)
PY
}

extract_client() {
  local archive=$1 target=$2 destination=$3
  python3 - "$archive" "$target" "$destination" <<'PY'
from pathlib import Path
import shutil
import stat
import sys
import zipfile

archive, target, dest = sys.argv[1], sys.argv[2], Path(sys.argv[3])
goos, goarch = target.split('/')
version = 'v0.0.23'
suffix = '.exe' if goos == 'windows' else ''
expected = {
    'tunnel-client' + suffix, 'cloudflared' + suffix,
    'cloudflared-manifest.json', 'LICENSE', 'NOTICE',
    f'tunnel-client-{version}-{goos}-{goarch}-licenses.txt',
    f'tunnel-client-{version}-{goos}-{goarch}.spdx.json',
}
with zipfile.ZipFile(archive) as z:
    names = set(z.namelist())
    if names != expected:
        raise SystemExit(f'unexpected tunnel-client archive entries: {sorted(names ^ expected)}')
    for info in z.infolist():
        if stat.S_ISLNK(info.external_attr >> 16):
            raise SystemExit(f'symlink in release archive: {info.filename}')
    for name in expected:
        output = dest / name
        output.parent.mkdir(parents=True, exist_ok=True)
        with z.open(name) as src, output.open('xb') as dst:
            shutil.copyfileobj(src, dst, length=1024 * 1024)
PY
}

write_provenance() {
  local target=$1 client_archive=$2 output=$3
  python3 - "$target" "$client_archive" "$output" <<'PY'
import hashlib
import json
import os
from pathlib import Path
import sys

target, archive, output = sys.argv[1:]
goos, goarch = target.split('/')
data = {
    'handcium_source': 'https://github.com/jayptl-me/handcium',
    'handcium_commit': os.environ['HANDCIUM_COMMIT'],
    'harness_source': 'https://github.com/jayptl-me/handcium-harness',
    'harness_commit': os.environ['HARNESS_COMMIT'],
    'tunnel_client_source': 'https://github.com/openai/tunnel-client',
    'tunnel_client_version': 'v0.0.23',
    'tunnel_client_archive': os.path.basename(archive),
    'tunnel_client_sha256': hashlib.sha256(Path(archive).read_bytes()).hexdigest(),
    'target': {'goos': goos, 'goarch': goarch},
}
Path(output).write_text(json.dumps(data, indent=2, sort_keys=True) + '\n')
PY
}

validate_payload() {
  local archive=$1 target=$2
  python3 - "$archive" "$target" <<'PY'
from pathlib import PurePosixPath
import json
import os
import stat
import sys
import zipfile

archive, target = sys.argv[1:]
goos, goarch = target.split('/')
suffix = '.exe' if goos == 'windows' else ''
required = {
    'bin/handcium' + suffix,
    'bin/handcium-harness' + suffix,
    'bin/tunnel-client' + suffix,
    'bin/cloudflared' + suffix,
    'bin/cloudflared-manifest.json',
    'build.json', 'extension/manifest.json',
    'licenses/Handcium-LICENSE', 'licenses/Handcium-Harness-LICENSE',
    'licenses/OpenAI-tunnel-client-LICENSE',
    'licenses/OpenAI-tunnel-client-NOTICE',
    'licenses/OpenAI-tunnel-client-THIRD-PARTY.txt',
    'licenses/OpenAI-tunnel-client-SBOM.json',
}
with zipfile.ZipFile(archive) as z:
    if z.testzip() is not None:
        raise SystemExit('corrupt generated payload')
    names = set(z.namelist())
    missing = required - names
    if missing:
        raise SystemExit(f'missing payload entries: {sorted(missing)}')
    for info in z.infolist():
        name = info.filename
        if not name or name.endswith('/') or name.startswith('/') or '\\' in name:
            raise SystemExit(f'invalid payload path: {name!r}')
        if '..' in PurePosixPath(name).parts or not stat.S_ISREG(info.external_attr >> 16):
            raise SystemExit(f'non-regular payload path: {name}')
    manifest = json.loads(z.read('extension/manifest.json'))
    build = json.loads(z.read('build.json'))
    if manifest.get('name') != 'Handcium' or build['handcium_commit'] != os.environ['HANDCIUM_COMMIT']:
        raise SystemExit('wrong Handcium source in payload')
    if build['target'] != {'goos': goos, 'goarch': goarch}:
        raise SystemExit('wrong target in payload')
PY
}

# The inline validator receives only public, non-secret provenance constants.
export HANDCIUM_COMMIT HARNESS_COMMIT

make_payload() {
  local target=$1
  local goos=${target%/*} goarch=${target#*/}
  local suffix= stage client_archive client_dir client_license
  if [[ $goos == windows ]]; then suffix=.exe; else suffix=; fi
  stage=$SCRATCH/build/$target/payload
  client_archive=$SCRATCH/downloads/tunnel-client-$TUNNEL_VERSION-$goos-$goarch.zip
  client_dir=$SCRATCH/build/$target/client
  mkdir -p "$stage/bin" "$stage/extension" "$stage/licenses" "$client_dir"
  if [[ ! -f $client_archive ]]; then
    printf 'Downloading OpenAI tunnel-client %s for %s\n' "$TUNNEL_VERSION" "$target"
    fetch "$TUNNEL_BASE/$(basename "$client_archive")" "$client_archive"
  fi
  actual_sum=$(checksum "$client_archive")
  test "${actual_sum%% *}" = "$(archive_sha256 "$target")"
  extract_client "$client_archive" "$target" "$client_dir"

  go_build "$SCRATCH/source/handcium" ./cmd/handcium "$goos" "$goarch" "$stage/bin/handcium$suffix"
  go_build "$SCRATCH/source/harness" ./cmd/handcium-harness "$goos" "$goarch" "$stage/bin/handcium-harness$suffix"
  cp "$client_dir/tunnel-client$suffix" "$stage/bin/tunnel-client$suffix"
  cp "$client_dir/cloudflared$suffix" "$stage/bin/cloudflared$suffix"
  cp "$client_dir/cloudflared-manifest.json" "$stage/bin/cloudflared-manifest.json"

  # The pinned public archive contains tracked files only; no generated browser
  # token or local extension directory is ever consulted.
  cp -R "$SCRATCH/source/handcium/extension/." "$stage/extension/"
  cp "$SCRATCH/source/handcium/LICENSE" "$stage/licenses/Handcium-LICENSE"
  cp "$SCRATCH/source/harness/LICENSE" "$stage/licenses/Handcium-Harness-LICENSE"
  cp "$client_dir/LICENSE" "$stage/licenses/OpenAI-tunnel-client-LICENSE"
  cp "$client_dir/NOTICE" "$stage/licenses/OpenAI-tunnel-client-NOTICE"
  client_license=tunnel-client-$TUNNEL_VERSION-$goos-$goarch-licenses.txt
  cp "$client_dir/$client_license" "$stage/licenses/OpenAI-tunnel-client-THIRD-PARTY.txt"
  cp "$client_dir/tunnel-client-$TUNNEL_VERSION-$goos-$goarch.spdx.json" \
    "$stage/licenses/OpenAI-tunnel-client-SBOM.json"
  write_provenance "$target" "$client_archive" "$stage/build.json"
  zip_tree "$stage" "$PAYLOAD.new"
  mv "$PAYLOAD.new" "$PAYLOAD"
  validate_payload "$PAYLOAD" "$target"
}

make_info_plist() {
  local output=$1 version
  version=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["version"])' \
    "$SCRATCH/source/handcium/extension/manifest.json")
  cat >"$output" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "https://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleDevelopmentRegion</key><string>en</string>
  <key>CFBundleExecutable</key><string>Handcium</string>
  <key>CFBundleIdentifier</key><string>me.jayptl.handcium.installer</string>
  <key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
  <key>CFBundleName</key><string>Handcium Setup</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>$version</string>
  <key>CFBundleVersion</key><string>$version</string>
  <key>NSHighResolutionCapable</key><true/>
</dict>
</plist>
EOF
}

# Check both the native executable header and presence of the exact payload that
# was embedded. This catches a stale package.zip even when a cross-build passes.
validate_artifact() {
  local artifact=$1 target=$2 payload=$3
  python3 - "$artifact" "$target" "$payload" <<'PY'
from pathlib import Path
import struct
import sys

artifact, target, payload = sys.argv[1:]
goos, goarch = target.split('/')
data = Path(artifact).read_bytes()
bundle = Path(payload).read_bytes()
if data.find(bundle) < 0:
    raise SystemExit(f'{artifact}: exact generated payload is not embedded')
if goos == 'linux':
    assert data[:5] == b'\x7fELF\x02', f'{artifact}: not a 64-bit ELF'
    machine = struct.unpack_from('<H', data, 18)[0]
    assert machine == {'amd64': 62, 'arm64': 183}[goarch], f'{artifact}: wrong ELF architecture'
elif goos == 'windows':
    offset = struct.unpack_from('<I', data, 0x3c)[0]
    assert data[:2] == b'MZ' and data[offset:offset+4] == b'PE\0\0', f'{artifact}: not PE32+'
    machine = struct.unpack_from('<H', data, offset + 4)[0]
    optional = struct.unpack_from('<H', data, offset + 20)[0]
    assert machine == {'amd64': 0x8664, 'arm64': 0xaa64}[goarch], f'{artifact}: wrong PE architecture'
    assert optional == 0x20b, f'{artifact}: not a 64-bit Windows executable'
else:
    assert data[:4] == b'\xcf\xfa\xed\xfe', f'{artifact}: not 64-bit Mach-O'
    cpu = struct.unpack_from('<I', data, 4)[0]
    assert cpu == {'amd64': 0x01000007, 'arm64': 0x0100000c}[goarch], f'{artifact}: wrong Mach-O architecture'
PY
}

build_target() {
  local target=$1 goos=${1%/*} goarch=${1#*/}
  local build_dir artifact installer actual_sum
  printf '\n==> Building %s/%s\n' "$goos" "$goarch"
  build_dir=$SCRATCH/build/$target
  mkdir -p "$build_dir"
  make_payload "$target"
  # Keep a copy for the final all-target validation and to restore Linux amd64.
  cp "$PAYLOAD" "$build_dir/package.zip"
  cp "$PAYLOAD" "$SCRATCH/source/harness/cmd/handcium-install/payload/package.zip"
  installer=$build_dir/handcium-install
  if [[ $goos == windows ]]; then installer=$installer.exe; fi
  go_build "$SCRATCH/source/harness" ./cmd/handcium-install "$goos" "$goarch" "$installer"
  validate_artifact "$installer" "$target" "$PAYLOAD"

  case $goos in
    linux)
      artifact=$DIST/Handcium-Setup-linux-$goarch
      cp "$installer" "$artifact"
      chmod 0755 "$artifact"
      ;;
    windows)
      artifact=$DIST/Handcium-Setup-windows-$goarch.exe
      cp "$installer" "$artifact"
      chmod 0755 "$artifact"
      ;;
    darwin)
      local app_stage=$build_dir/app-stage
      local app=$app_stage/Handcium.app
      mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
      cp "$installer" "$app/Contents/MacOS/Handcium"
      chmod 0755 "$app/Contents/MacOS/Handcium"
      make_info_plist "$app/Contents/Info.plist"
      printf 'APPL????' >"$app/Contents/PkgInfo"
      # Native ad-hoc signing is a separate hosted test on an extracted copy.
      # An unsigned package is not Developer ID signed or notarized.
      artifact=$DIST/Handcium-Setup-darwin-$goarch-unsigned.zip
      zip_tree "$app_stage" "$artifact.tmp"
      mv "$artifact.tmp" "$artifact"
      ;;
  esac
  printf 'Built %s\n' "$artifact"
}

for target in "${TARGETS[@]}"; do
  build_target "$target"
done

# A bare go build in this checkout must not accidentally embed the final
# cross-compiled Windows target. Restore the first Linux amd64 payload if built.
if [[ -f $SCRATCH/build/linux/amd64/package.zip ]]; then
  cp "$SCRATCH/build/linux/amd64/package.zip" "$PAYLOAD"
fi

python3 - "$DIST" "${TARGETS[@]}" <<'PY'
from pathlib import Path
import hashlib
import sys

out = Path(sys.argv[1])
artifacts = []
for target in sys.argv[2:]:
    goos, arch = target.split('/')
    if goos == 'darwin':
        suffix = '-unsigned.zip'
    elif goos == 'windows':
        suffix = '.exe'
    else:
        suffix = ''
    path = out / f'Handcium-Setup-{goos}-{arch}{suffix}'
    digest = hashlib.sha256(path.read_bytes()).hexdigest()
    artifacts.append(f'{digest}  {path.name}')
(out / 'SHA256SUMS').write_text('\n'.join(artifacts) + '\n')
print('\n' + '\n'.join(artifacts))
PY
