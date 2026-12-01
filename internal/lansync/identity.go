package lansync

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const pairingPrefix = "echoconnect-v2"

var errUntrustedPeer = errors.New("Echo Connect peer is not trusted")

type peerPin struct {
	id          string
	fingerprint [sha256.Size]byte
}

// ParsePairingCode reads a card the user received directly from the other device.
func ParsePairingCode(code string) (deviceID, fingerprint string, err error) {
	parts := strings.SplitN(strings.TrimSpace(code), ":", 3)
	if len(parts) != 3 || parts[0] != pairingPrefix {
		return "", "", errors.New("invalid Echo Connect pairing code")
	}
	if _, err := newPeerPin(parts[1], parts[2]); err != nil {
		return "", "", err
	}
	return parts[1], parts[2], nil
}

func validDeviceID(id string) bool {
	if len(id) < 1 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func newPeerPin(id, fingerprint string) (peerPin, error) {
	var p peerPin
	if !validDeviceID(id) || len(fingerprint) != sha256.Size*2 || fingerprint != strings.ToLower(fingerprint) {
		return p, errors.New("invalid Echo Connect pairing code")
	}
	if _, err := hex.Decode(p.fingerprint[:], []byte(fingerprint)); err != nil {
		return peerPin{}, errors.New("invalid Echo Connect pairing code")
	}
	p.id = id
	return p, nil
}

func (p peerPin) verifies(certs []*x509.Certificate) bool {
	if p.id == "" || len(certs) == 0 {
		return false
	}
	cert := certs[0]
	now := time.Now()
	if now.Before(cert.NotBefore) || now.After(cert.NotAfter) {
		return false
	}
	fingerprint := sha256.Sum256(cert.Raw)
	return subtle.ConstantTimeCompare(p.fingerprint[:], fingerprint[:]) == 1
}

func loadIdentity(dir string) (tls.Certificate, error) {
	if dir == "" {
		return tls.Certificate{}, errors.New("Echo Connect identity directory is missing")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return tls.Certificate{}, err
	}
	path := filepath.Join(dir, "echo-connect-identity.pem")
	cert, err := readIdentity(path)
	if !errors.Is(err, os.ErrNotExist) {
		return cert, err
	}

	encoded, err := generateIdentity()
	if err != nil {
		return tls.Certificate{}, err
	}
	// Stage the whole identity before publishing so simultaneous starts cannot replace a key.
	file, err := os.CreateTemp(dir, ".echo-connect-identity-*")
	if err != nil {
		return tls.Certificate{}, err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(encoded)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return tls.Certificate{}, err
	}
	if err := os.Link(file.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return tls.Certificate{}, err
	}
	return readIdentity(path)
}

func readIdentity(path string) (tls.Certificate, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return tls.Certificate{}, err
	}
	if !info.Mode().IsRegular() {
		return tls.Certificate{}, errors.New("invalid Echo Connect identity file")
	}
	if err := os.Chmod(path, 0600); err != nil {
		return tls.Certificate{}, err
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return tls.Certificate{}, err
	}
	cert, err := tls.X509KeyPair(pem, pem)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load Echo Connect identity: %w", err)
	}
	if key, ok := cert.PrivateKey.(*ecdsa.PrivateKey); !ok || key.Curve != elliptic.P256() || len(cert.Certificate) != 1 {
		return tls.Certificate{}, errors.New("invalid Echo Connect identity key")
	}
	return cert, nil
}

func generateIdentity() ([]byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	serial.Add(serial, big.NewInt(1))
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "Echo Connect"},
		NotBefore:    now.Add(-24 * time.Hour),
		NotAfter:     now.AddDate(20, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...), nil
}
