# mrtp

mrtp is a relay server for real-time media over MoQ and WebRTC.

**Status:** work in progress. APIs, command line flags and wire formats change
without notice. The previous version (RTP over QUIC, GStreamer pipelines,
SCReAM and NADA experiments) is available at the tag
[`v1-final`](https://github.com/mengelbart/mrtp/tree/v1-final).

## Features

- A relay that forwards MoQ and WebRTC tracks and bridges them in both
  directions.
- Per-subscriber congestion control from [cca](https://github.com/mengelbart/cca)
  (by default `gcc` for WebRTC and `copa` for QUIC). WebRTC feedback is CCFB
  (RFC 8888) or transport-cc, `-webrtc-ecn` enables ECN with CCFB.
- A pipeline framework with elements for fake and IVF sources, IVF sinks and
  RTP packetization.
- MoQ publisher and subscriber clients and a browser test page for the WebRTC
  side.

## Build

mrtp needs Go 1.27.

```
go build ./cmd/mrtp
```

`go.mod` replaces quic-go with [a fork](https://github.com/mengelbart/quic-go)
that provides the hooks cca needs. The command uses it for `-cc` and the pacing
rate. The library packages build against upstream quic-go and signal no rate
unless given a `PacingRate` function. MoQ support comes from
[moqtransport](https://github.com/mengelbart/moqtransport) v0.5.0, WebRTC from
[rtc](https://github.com/mengelbart/rtc).

## Usage

Run the relay. Without `-cert` and `-key` it uses a self-signed certificate.

```
mrtp relay
```

Publish a fake video track and subscribe to it over MoQ:

```
mrtp moq-pub -insecure
mrtp moq-sub -insecure -frame-log -
```

Serve the browser test page and allow its origin at the relay:

```
mrtp relay -webrtc-origins http://localhost:8081
mrtp webpage
```

`mrtp <command> -h` lists the flags of each command.

### Webcam demo

Stream a webcam of a Linux machine to a browser on another machine. The
publisher captures and encodes VP8 with `ffmpeg` and sends it over MoQ to the
relay, which bridges it to WebRTC:

```
scripts/webcam-demo.sh address [moq-pub flags]
```

`address` is the IP address of this machine that the viewer can reach. The
script prints the URL to open in the browser. Flags such as
`-device /dev/video2`, `-size 640x480` or `-rate 800000` select the camera, size
and bitrate.

The viewer needs to reach TCP ports 8080 (signaling) and 8081 (page) and UDP
port 50000 (media). With firewalld, open them until the next reboot or firewall
reload with:

```
sudo firewall-cmd --zone=public --add-port=8080/tcp --add-port=8081/tcp --add-port=50000/udp
```

Replace `public` with the zone of the interface that has `address`, see
`firewall-cmd --get-active-zones`. Interfaces not listed there use the default
zone, see `firewall-cmd --get-default-zone`.

There is no access control: anyone who can reach the address can watch and
publish. The bitrate is fixed and does not adapt to the network.

## Packages

- `github.com/mengelbart/mrtp`: element interfaces, media formats and control
  events
- `pipeline`: pipeline graphs, runner and generic elements
- `element/...`: fake source, IVF files, RTP packetizer and depacketizer
- `relay`: tracks, subscriptions and the bridges between units
- `moq`, `webrtc`: protocol adapters of the relay
- `cmd/mrtp`: the `mrtp` command

## License

MIT, see [LICENSE](LICENSE).
