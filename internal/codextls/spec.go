package codextls

import (
	tls "github.com/refraction-networking/utls"
)

// Profile selects the ClientHello reproduced for one connection.
type Profile uint8

const (
	// ProfileRustls matches the official client's WebSocket transport.
	ProfileRustls Profile = iota
	// ProfileOpenSSL matches the official Linux client's HTTPS transport.
	ProfileOpenSSL
)

const (
	extensionEncryptThenMAC uint16 = 22

	groupX448      tls.CurveID = 0x001e
	groupFFDHE2048 tls.CurveID = 0x0100
	groupFFDHE3072 tls.CurveID = 0x0101
)

// Both specs reproduce ClientHellos captured on 2026-12-22 from the official
// codex 0.179.0 x86_64-unknown-linux-musl release. Neither transport offers ALPN,
// so both speak HTTP/1.1. Capture again whenever the default client version in
// this repository moves to a release that upgrades rustls or OpenSSL.

func clientHelloSpec(profile Profile) *tls.ClientHelloSpec {
	if profile == ProfileOpenSSL {
		return opensslClientHelloSpec()
	}
	return rustlsClientHelloSpec()
}

// rustlsClientHelloSpec reproduces rustls 0.23 with the aws-lc-rs provider, which
// shuffles its extensions for every handshake.
func rustlsClientHelloSpec() *tls.ClientHelloSpec {
	return &tls.ClientHelloSpec{
		CipherSuites: []uint16{
			0x1302, 0x1301, 0x1303,
			0xc02c, 0xc02b, 0xcca9,
			0xc030, 0xc02f, 0xcca8,
			0x00ff, // TLS_EMPTY_RENEGOTIATION_INFO_SCSV
		},
		CompressionMethods: []uint8{0},
		Extensions: tls.ShuffleChromeTLSExtensions([]tls.TLSExtension{
			&tls.SNIExtension{},
			&tls.StatusRequestExtension{},
			&tls.SupportedCurvesExtension{Curves: []tls.CurveID{tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384}},
			&tls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
				0x0503, 0x0403, 0x0603, 0x0807, 0x0806, 0x0805, 0x0804, 0x0601, 0x0501, 0x0401, 0x0904, 0x0905, 0x0906,
			}},
			&tls.ExtendedMasterSecretExtension{},
			&tls.SessionTicketExtension{},
			&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
			&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
			&tls.KeyShareExtension{KeyShares: []tls.KeyShare{{Group: tls.X25519MLKEM768}, {Group: tls.X25519}}},
		}),
	}
}

// opensslClientHelloSpec reproduces OpenSSL 3.6 as configured by rust-openssl. The
// extension order is fixed.
func opensslClientHelloSpec() *tls.ClientHelloSpec {
	return &tls.ClientHelloSpec{
		CipherSuites: []uint16{
			0x1302, 0x1303, 0x1301,
			0xc02c, 0xc030, 0x009f, 0xcca9, 0xcca8, 0xccaa, 0xc02b, 0xc02f, 0x009e,
			0xc024, 0xc028, 0x006b, 0xc023, 0xc027, 0x0067,
			0xc00a, 0xc014, 0x0039, 0xc009, 0xc013, 0x0033,
			0x009d, 0x009c, 0x003d, 0x003c, 0x0035, 0x002f,
		},
		CompressionMethods: []uint8{0},
		Extensions: []tls.TLSExtension{
			&tls.RenegotiationInfoExtension{Renegotiation: tls.RenegotiateOnceAsClient},
			&tls.SNIExtension{},
			&tls.SupportedPointsExtension{SupportedPoints: []byte{0}},
			&tls.SupportedCurvesExtension{Curves: []tls.CurveID{
				tls.X25519MLKEM768, tls.X25519, tls.CurveP256, groupX448, tls.CurveP384, tls.CurveP521, groupFFDHE2048, groupFFDHE3072,
			}},
			&tls.SessionTicketExtension{},
			&tls.GenericExtension{Id: extensionEncryptThenMAC},
			&tls.ExtendedMasterSecretExtension{},
			&tls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []tls.SignatureScheme{
				0x0905, 0x0906, 0x0904,
				0x0403, 0x0503, 0x0603, 0x0807, 0x0808, 0x081a, 0x081b, 0x081c,
				0x0809, 0x080a, 0x080b, 0x0804, 0x0805, 0x0806,
				0x0401, 0x0501, 0x0601, 0x0303, 0x0301, 0x0302, 0x0402, 0x0502, 0x0602,
			}},
			&tls.SupportedVersionsExtension{Versions: []uint16{tls.VersionTLS13, tls.VersionTLS12}},
			&tls.PSKKeyExchangeModesExtension{Modes: []uint8{tls.PskModeDHE}},
			&tls.KeyShareExtension{KeyShares: []tls.KeyShare{{Group: tls.X25519MLKEM768}, {Group: tls.X25519}}},
		},
	}
}
