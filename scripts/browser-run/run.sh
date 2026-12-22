#!/usr/bin/env bash
# Runs the relay, the test page and headless Chrome with a fake camera, then
# drives the page with drive.mjs. Arguments go to drive.mjs, for example:
#
#   run.sh alice bob:sub
#   run.sh --duration 30 alice:pub:codec=VP9 bob carol:sub --leave 1
#   run.sh alice:pub:codec=H264 pion:pion
#
# pion participants write the video they receive to $OUT.
#
# Environment:
#   CHROME        Chrome binary (google-chrome)
#   CHROME_FLAGS  extra Chrome flags, e.g. --no-sandbox inside a sandbox
#   RELAY_FLAGS   extra relay flags, e.g. "-webrtc-cc none"
#   OUT           directory for the logs (a new temporary directory)
#   MOQ_PORT, RELAY_PORT, UDP_PORT, PAGE_PORT, CDP_PORT
#                 ports (4443, 8080, 50000, 8081, 9333)
set -euo pipefail
unset CDPATH

dir=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$dir/../.." && pwd)
CHROME=${CHROME:-google-chrome}
OUT=${OUT:-$(mktemp -d)}
MOQ_PORT=${MOQ_PORT:-4443}
RELAY_PORT=${RELAY_PORT:-8080}
UDP_PORT=${UDP_PORT:-50000}
PAGE_PORT=${PAGE_PORT:-8081}
CDP_PORT=${CDP_PORT:-9333}
mkdir -p "$OUT"

pids=()
cleanup() {
	for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
	wait 2>/dev/null || true
	echo "logs in $OUT"
}
trap cleanup EXIT

(cd "$root" && go build -o "$OUT/mrtp" ./cmd/mrtp)
(cd "$root/webrtc/pioncheck" && go build -o "$OUT/pionpeer" ./cmd/pionpeer)

# shellcheck disable=SC2086
"$OUT/mrtp" relay -addr "127.0.0.1:$MOQ_PORT" \
	-webrtc-http "127.0.0.1:$RELAY_PORT" -webrtc-udp "127.0.0.1:$UDP_PORT" -webrtc-loopback \
	-webrtc-origins "http://localhost:$PAGE_PORT" ${RELAY_FLAGS:-} >"$OUT/relay.log" 2>&1 &
pids+=($!)
"$OUT/mrtp" webpage -addr "localhost:$PAGE_PORT" -relay "ws://127.0.0.1:$RELAY_PORT/ws" >"$OUT/page.log" 2>&1 &
pids+=($!)
# shellcheck disable=SC2086
"$CHROME" --headless=new --no-first-run --user-data-dir="$OUT/chrome-profile" \
	--remote-debugging-port="$CDP_PORT" --use-fake-ui-for-media-stream --use-fake-device-for-media-stream \
	${CHROME_FLAGS:-} about:blank >"$OUT/chrome.log" 2>&1 &
pids+=($!)

node "$dir/drive.mjs" --cdp "http://127.0.0.1:$CDP_PORT" --page "http://localhost:$PAGE_PORT/" \
	--pion "$OUT/pionpeer" --out "$OUT" "$@"
