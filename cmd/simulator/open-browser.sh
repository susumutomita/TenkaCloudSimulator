#!/bin/sh
# Opens a separate Chrome that reaches the resources of this simulation by their
# names in AWS. It starts with every published page, or with the addresses and
# switches that you give. It ends, and forgets its profile, when you quit that
# browser.
set -eu

fail() { printf '%s\n' "open-browser: $*" >&2; exit 1; }

dir=$(CDPATH= cd "$(dirname "$0")" && pwd -P)
[ -s "$dir/browser-rules" ] && [ -s "$dir/browser-pins" ] || fail 'the simulation has no resources for a browser yet.'
if [ $# -eq 0 ]; then
    set -f # one address per line
    # shellcheck disable=SC2046
    set -- $(cat "$dir/browser-pages")
    set +f
    [ $# -gt 0 ] || fail 'no page is published yet.'
fi
browser=${CHROME_PATH:-}
for name in google-chrome google-chrome-stable chromium chromium-browser \
    '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome' \
    "${HOME:-}/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
    /Applications/Chromium.app/Contents/MacOS/Chromium; do
    [ -z "$browser" ] || break
    browser=$(command -v "$name" || true)
done
[ -n "$browser" ] || fail 'Chrome was not found. Set CHROME_PATH=/path/to/chrome.'
profile=$(mktemp -d "${TMPDIR:-/tmp}/simulator-browser.XXXXXX")
trap 'rm -rf "$profile"' 0
trap 'exit 130' INT
trap 'exit 143' TERM
printf '%s\n' 'Use the new browser window. Quit that browser to end this command.'
"$browser" "--user-data-dir=$profile" --no-first-run --no-default-browser-check \
    --disable-background-networking --disable-sync --no-proxy-server \
    "--host-resolver-rules=$(cat "$dir/browser-rules")" \
    "--ignore-certificate-errors-spki-list=$(cat "$dir/browser-pins")" "$@" >/dev/null 2>&1 ||
    fail "the browser $browser ended with status $?."
