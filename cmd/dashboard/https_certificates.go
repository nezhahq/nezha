package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log"
	"slices"
	"sync/atomic"
	"time"
)

// Handshakes only read a fully checked pair. Reload both files together so
// atomic symlink replacements and renewals preserving timestamps work too.
type dashboardCertificates struct {
	active atomic.Pointer[tls.Certificate]
}

func (certs *dashboardCertificates) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return certs.active.Load(), nil
}

func (certs *dashboardCertificates) reload(certPath, keyPath string, now time.Time) error {
	next, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return err
	}
	if slices.EqualFunc(next.Certificate, certs.active.Load().Certificate, bytes.Equal) {
		return nil
	}
	for _, der := range next.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return err
		}
		if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
			return errors.New("certificate outside validity period")
		}
	}
	certs.active.Store(&next)
	log.Print("NEZHA>> Dashboard HTTPS certificate reloaded")
	return nil
}

func (certs *dashboardCertificates) watch(ctx context.Context, certPath, keyPath string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	failed := false
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			err := certs.reload(certPath, keyPath, now)
			if err != nil && !failed {
				log.Printf("NEZHA>> Keeping previous HTTPS certificate after reload failed: %v", err)
			}
			failed = err != nil
		}
	}
}
