module github.com/mengelbart/mrtp/v2

go 1.27

require (
	github.com/mengelbart/moqtransport v0.5.0
	github.com/mengelbart/netsim v0.0.0-20261210130612-274a31f74802
	github.com/mengelbart/syncodec v0.0.0-20261205161837-d61d3feb6b9d
	github.com/quic-go/quic-go v0.66.0
)

require (
	github.com/mengelbart/cca v0.0.0-20261210125654-b95967839904 // indirect
	github.com/mengelbart/qlog v0.1.0 // indirect
	golang.org/x/crypto v0.55.0 // indirect
	golang.org/x/net v0.58.0 // indirect
	golang.org/x/sync v0.22.0 // indirect
	golang.org/x/sys v0.47.0 // indirect
	golang.org/x/time v0.14.0 // indirect
)

replace github.com/quic-go/quic-go => github.com/mengelbart/quic-go v0.7.1-0.20261210113825-490e6f603088
