module github.com/mengelbart/mrtp/webrtc/pioncheck

go 1.27

require (
	github.com/mengelbart/cca v0.0.0-20261222161740-90316acbe220
	github.com/mengelbart/mrtp v0.0.0-00010101000000-000000000000
	github.com/mengelbart/rtc v0.0.0-20261222162554-90882f2c4392
	github.com/pion/ice/v4 v4.4.9
	github.com/pion/interceptor v0.1.51
	github.com/pion/rtcp v1.2.20
	github.com/pion/rtp v1.10.6
	github.com/pion/sdp/v3 v3.0.20
	github.com/pion/webrtc/v4 v4.2.29
	github.com/quic-go/quic-go v0.66.0
	golang.org/x/net v0.65.0
)

require (
	github.com/google/uuid v1.6.0 // indirect
	github.com/mengelbart/cca/pion/rtcpfb v0.0.0-20261222161740-90316acbe220 // indirect
	github.com/mengelbart/moqtransport v0.5.0 // indirect
	github.com/mengelbart/netsim v0.0.0-20261212115922-9e36af7e35ee // indirect
	github.com/mengelbart/qlog v0.1.0 // indirect
	github.com/pion/datachannel v1.6.4 // indirect
	github.com/pion/dtls/v3 v3.1.16 // indirect
	github.com/pion/dtls/v4 v4.0.3 // indirect
	github.com/pion/ice/v5 v5.0.0-rc.11 // indirect
	github.com/pion/logging v0.2.4 // indirect
	github.com/pion/mdns/v2 v2.2.2 // indirect
	github.com/pion/randutil v0.1.0 // indirect
	github.com/pion/sctp v1.12.1 // indirect
	github.com/pion/srtp/v3 v3.1.3 // indirect
	github.com/pion/stun/v4 v4.0.1 // indirect
	github.com/pion/stun/v5 v5.0.0-rc.4 // indirect
	github.com/pion/transport/v5 v5.1.6 // indirect
	github.com/pion/turn/v5 v5.1.3 // indirect
	github.com/pion/turn/v6 v6.0.0-rc.2 // indirect
	github.com/wlynxg/anet v0.0.5 // indirect
	golang.org/x/crypto v0.61.0 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/time v0.14.0 // indirect
)

replace github.com/mengelbart/mrtp => ../..

replace github.com/quic-go/quic-go => github.com/mengelbart/quic-go v0.7.1-0.20261214162849-3cd862943e52
