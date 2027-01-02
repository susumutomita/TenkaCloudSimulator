#!/bin/sh
# Starts an application's own script with the current simulator:
#
#   cd your-application
#   /path/to/TenkaCloudSimulator/scripts/start-with.sh make local
#
# It updates and builds this checkout and then runs the command in the directory
# in which you are. The command finds the simulator in TENKA_SIMULATOR and PATH.
# START_WITH_RUST=1 builds the Rust program in rust/ instead of the Go program.
set -eu

fail() { printf '%s\n' "start-with: $*" >&2; exit 1; }
note() { printf '%s\n' "[TenkaCloud Simulator] $*"; }

# An update can replace this file, so the shell reads all of it first.
main() {
    [ $# -gt 0 ] || fail 'name the command that starts your application, such as: start-with.sh make local'
    repo=$(CDPATH= cd "$(dirname "$0")/.." && pwd -P)
    binary=$repo/dist/tenkacloud-simulator
    case ${START_WITH_RUST:-0} in
        0)
            compile=compile_go go_command=${GO:-go}
            command -v "$go_command" >/dev/null 2>&1 || fail 'Go is required to build the simulator. Install Go 1.26 or set GO=/path/to/go.'
            ;;
        1)
            compile=compile_rust cargo_command=${CARGO:-cargo}
            command -v "$cargo_command" >/dev/null 2>&1 || fail 'Rust is required to build the simulator. Install it with rustup or set CARGO=/path/to/cargo.'
            ;;
        *) fail 'START_WITH_RUST is 1 for the Rust program or 0 for the Go program.' ;;
    esac
    update
    build
    engine
    export TENKA_SIMULATOR="$binary" PATH="$repo/dist:$PATH"
    exec "$@"
}

# Only a clean main moves, and only forward. Other work stays as it is.
update() {
    branch=$(git -C "$repo" symbolic-ref --quiet --short HEAD || echo 'no branch')
    if [ "${START_WITH_UPDATE:-1}" = 0 ]; then
        note 'Not updated, because START_WITH_UPDATE=0.'
    elif [ "$branch" != main ]; then
        note "Not updated, because $repo is on $branch. To get the newest version: git -C '$repo' switch main"
    elif [ -n "$(git -C "$repo" status --porcelain --untracked-files=no)" ]; then
        note "Not updated, because $repo has changes that are not committed."
    elif ! git -C "$repo" pull --quiet --ff-only; then
        note 'Not updated, because git pull failed. This start uses the version that you have.'
    fi
}

# A failed build never leaves an older program to start.
build() {
    mkdir -p "$repo/dist"
    [ ! -d "$binary" ] || fail "$binary is a directory."
    staged=$(mktemp "$repo/dist/.simulator-start.XXXXXX")
    trap 'rm -f "$staged"' 0
    trap 'exit 130' INT
    trap 'exit 143' TERM
    note "Building $(git -C "$repo" log -1 --format='%h of %cs' 2>/dev/null || echo 'the current source')…"
    "$compile" "$staged" ||
        fail 'the build failed, so your application was not started.'
    mv -f "$staged" "$binary"
    trap - 0 INT TERM
}

compile_go() {
    (cd "$repo" && GOOS= GOARCH= CGO_ENABLED=0 "$go_command" build -trimpath -ldflags='-s -w' -o "$1" ./cmd/simulator)
}

# The directory of the workspace selects the compiler that rust-toolchain.toml names.
compile_rust() {
    (cd "$repo/rust" && "$cargo_command" build --locked --release --package tenkacloud-simulator --target-dir "$repo/rust/target") &&
        cp "$repo/rust/target/release/tenkacloud-simulator" "$1" && chmod 755 "$1"
}

# The emulator, functions and builds share the memory of the container engine.
engine() {
    found=$(docker info --format '{{.MemTotal}} {{.Name}}' 2>/dev/null) || return 0
    memory=${found%% *}
    case $memory in '' | *[!0-9]*) return 0 ;; esac
    [ "$memory" -lt 7000000000 ] || return 0
    note "Your container engine has only $((memory / 1048576)) MiB of memory. Give it 8 GiB, or the emulator and builds can stop without a message."
    [ "${found#* }" != colima ] || note 'With Colima: colima stop && colima start --memory 8'
}

main "$@"
