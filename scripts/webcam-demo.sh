#!/usr/bin/env bash
# Streams a webcam to browsers that can reach this machine: runs the relay, the
# viewer page and a MoQ publisher, whose video the relay bridges to WebRTC.
#
#   webcam-demo.sh 192.168.1.10
#   webcam-demo.sh 192.168.1.10 -device /dev/video2 -size 640x480 -rate 800000
#
# The first argument is the IP address to listen on, which the viewer must be
# able to reach. Further arguments go to mrtp moq-pub.
#
# Environment:
#   ROOM  room of the stream (test)
#   MOQ_PORT, RELAY_PORT, UDP_PORT, PAGE_PORT
#         ports (4443, 8080, 50000, 8081)
set -euo pipefail
unset CDPATH

root=$(cd "$(dirname "$0")/.." && pwd)
ROOM=${ROOM:-test}
MOQ_PORT=${MOQ_PORT:-4443}
RELAY_PORT=${RELAY_PORT:-8080}
UDP_PORT=${UDP_PORT:-50000}
PAGE_PORT=${PAGE_PORT:-8081}

if [[ $# -eq 0 || $1 == -* ]]; then
	echo "usage: $0 address [moq-pub flags]" >&2
	exit 2
fi
ip=$1
shift
if ! command -v ffmpeg >/dev/null; then
	echo "ffmpeg not found" >&2
	exit 1
fi

tmp=$(mktemp -d)
pids=()
cleanup() {
	for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
	wait 2>/dev/null || true
	rm -rf "$tmp"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

(cd "$root" && go build -o "$tmp/mrtp" ./cmd/mrtp)

"$tmp/mrtp" relay -addr "127.0.0.1:$MOQ_PORT" \
	-webrtc-http "$ip:$RELAY_PORT" -webrtc-udp "$ip:$UDP_PORT" -webrtc-nat1to1 "$ip" \
	-webrtc-origins "http://$ip:$PAGE_PORT" -webrtc-cc none &
pids+=($!)
"$tmp/mrtp" webpage -addr "$ip:$PAGE_PORT" -relay "ws://$ip:$RELAY_PORT/ws" &
pids+=($!)
sleep 1
"$tmp/mrtp" moq-pub -insecure -relay "127.0.0.1:$MOQ_PORT" -source webcam \
	-namespace "$ROOM/webcam" -rate 1500000 -gop 30 "$@" &
pids+=($!)

echo
echo "Watch at http://$ip:$PAGE_PORT/watch.html?room=$ROOM"
echo

# Any process that ends stops the demo.
wait -n
