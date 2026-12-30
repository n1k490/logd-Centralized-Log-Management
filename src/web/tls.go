package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"logd/internal/state"
)

// TLS prepares the certificate: an own one (auto), one from files (file) or none (off).
func TLS(mode, cert, key, dir string) (*tls.Config, error) {
	switch mode {
	case "off":
		return nil, nil
	case "file":
		if _, err := tls.LoadX509KeyPair(cert, key); err != nil {
			return nil, fmt.Errorf("web_cert, web_key: %w", err)
		}
		// read again for every new connection when the file is new, so that a renewed certificate needs no restart
		var have *tls.Certificate
		var at time.Time
		return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: cached(func() (*tls.Certificate, error) {
			st, err := os.Stat(cert)
			if have != nil && (err != nil || st.ModTime().Equal(at)) {
				return have, nil
			}
			c, err := tls.LoadX509KeyPair(cert, key)
			if err != nil {
				if have != nil {
					return have, nil
				}
				return nil, err
			}
			have, at = &c, st.ModTime()
			return have, nil
		})}, nil
	}
	cert, key = filepath.Join(dir, "web.crt"), filepath.Join(dir, "web.key")
	c, err := tls.LoadX509KeyPair(cert, key)
	if err != nil || c.Leaf == nil || time.Until(c.Leaf.NotAfter) < 14*24*time.Hour {
		if err := selfSigned(cert, key); err != nil {
			return nil, fmt.Errorf("own certificate: %w", err)
		}
		if c, err = tls.LoadX509KeyPair(cert, key); err != nil {
			return nil, err
		}
	}
	log.Printf("web: own certificate, SHA-256 fingerprint %X", sha256.Sum256(c.Certificate[0]))
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{c}}, nil
}

func cached(f func() (*tls.Certificate, error)) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	lock := make(chan struct{}, 1)
	return func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		lock <- struct{}{}
		defer func() { <-lock }()
		return f()
	}
}

func selfSigned(cert, key string) error {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return err
	}
	name, _ := os.Hostname()
	now := time.Now()
	t := x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "logd " + name}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(820 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true, DNSNames: []string{"localhost"},
	}
	if name != "" && name != "localhost" {
		t.DNSNames = append(t.DNSNames, name)
	}
	if list, err := net.InterfaceAddrs(); err == nil {
		for _, a := range list {
			if n, ok := a.(*net.IPNet); ok && !n.IP.IsLinkLocalUnicast() {
				t.IPAddresses = append(t.IPAddresses, n.IP)
			}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, &t, &t, &k.PublicKey, k)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		return err
	}
	if err := state.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})); err != nil {
		return err
	}
	return state.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
