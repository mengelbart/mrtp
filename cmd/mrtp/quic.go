package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"math/big"
	"time"

	"github.com/mengelbart/mrtp/moq"
	"github.com/quic-go/quic-go"
)

// quicFlags are the QUIC flags shared by all commands.
type quicFlags struct {
	cc       string
	insecure bool
}

func (f *quicFlags) register(fs *flag.FlagSet, client bool) {
	fs.StringVar(&f.cc, "cc", "copa", "congestion controller of the QUIC connections: reno or a cca registry name (copa, gcc)")
	if client {
		fs.BoolVar(&f.insecure, "insecure", false, "skip verification of the relay's certificate")
	}
}

func (f *quicFlags) config() *quic.Config {
	return &quic.Config{CongestionControl: f.cc}
}

// pacingRate reads the congestion controller's rate, which the quic-go fork
// provides.
func pacingRate(qc *quic.Conn) uint64 { return qc.ConnectionStats().PacingRate }

func (f *quicFlags) clientTLS() *tls.Config {
	return &tls.Config{InsecureSkipVerify: f.insecure, NextProtos: []string{moq.ALPN}}
}

// serverTLS loads certFile and keyFile, or makes a self-signed certificate if
// both are empty.
func serverTLS(certFile, keyFile string) (*tls.Config, error) {
	var cert tls.Certificate
	var err error
	if certFile == "" && keyFile == "" {
		cert, err = selfSigned()
	} else {
		cert, err = tls.LoadX509KeyPair(certFile, keyFile)
	}
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{moq.ALPN}}, nil
}

func selfSigned() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}
