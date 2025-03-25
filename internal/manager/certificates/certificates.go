package certificates

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-acme/lego/v4/certificate"
	"github.com/sirupsen/logrus"
)

type Config struct {
	CertDir          string
	WebRootDir       string
	HTTPProviderPort string
	Logger           *logrus.Logger
	TlsStaging       bool
}

type DomainInfo struct {
	email string
}

type Manager struct {
	config Config
	logger *logrus.Logger
	// Key is domain name to ensure uniqueness
	domains     map[string]DomainInfo
	domainMutex sync.RWMutex

	// Context for cancellation
	ctx    context.Context
	cancel context.CancelFunc

	// Client manager for handling ACME clients based on email. One client per email.
	clientManager *ClientManager
}

func NewManager(config Config) (*Manager, error) {
	if config.Logger == nil {
		config.Logger = logrus.New()
	}

	// Create directories if they don't exist
	if err := os.MkdirAll(config.CertDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create certificate directory: %w", err)
	}

	if err := os.MkdirAll(config.WebRootDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create webroot directory: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	clientManager, err := NewClientManager(config.CertDir, config.TlsStaging, config.HTTPProviderPort)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create client manager: %w", err)
	}

	m := &Manager{
		config:        config,
		logger:        config.Logger,
		domains:       make(map[string]DomainInfo),
		ctx:           ctx,
		cancel:        cancel,
		clientManager: clientManager,
	}

	return m, nil
}

type DomainEmail struct {
	Domain string
	Email  string
}

func (m *Manager) Start() {
	go m.renewalLoop()
}

func (m *Manager) Stop() {
	if m.clientManager.sharedHTTPProvider != nil {
		err := m.clientManager.sharedHTTPProvider.CleanUp("", "", "")
		if err != nil {
			m.logger.Errorf("Failed to clean up HTTP provider: %v", err)
		}
	}
	m.cancel()
}

func (m *Manager) AddDomains(pairs []DomainEmail) {
	m.domainMutex.Lock()
	defer m.domainMutex.Unlock()

	for _, pair := range pairs {
		if _, exists := m.domains[pair.Domain]; exists {
			m.logger.Warnf("Domain %s already managed", pair.Domain)
			continue
		}

		m.domains[pair.Domain] = DomainInfo{
			email: pair.Email,
		}
	}
}

func (m *Manager) RemoveDomain(domain string) {
	m.domainMutex.Lock()
	defer m.domainMutex.Unlock()

	delete(m.domains, domain)
}

func (m *Manager) Refresh() {
	m.domainMutex.Lock()
	defer m.domainMutex.Unlock()

	// Trigger a renewal check immediately
	m.checkRenewals()
}

// renewalLoop periodically checks for certificates that need renewal
func (m *Manager) renewalLoop() {
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	// Do an initial check
	m.checkRenewals()

	for {
		select {
		case <-ticker.C:
			m.checkRenewals()
		case <-m.ctx.Done():
			return
		}
	}
}

func (m *Manager) checkRenewals() {
	// Copy the current state of m.domains into a local map.
	// This is necessary because holding the lock while doing I/O operations like
	// file stat and certificate parsing could block other goroutines that need to add
	// or remove domains. By working on a copy, we ensure thread-safe read access without
	// holding the lock during potentially long-running operations.
	m.domainMutex.RLock()
	domains := make(map[string]DomainInfo, len(m.domains))
	maps.Copy(domains, m.domains)
	m.domainMutex.RUnlock()

	for domain, data := range domains {
		// Check if certificate exists and needs renewal
		certFile := filepath.Join(m.config.CertDir, domain+".crt")
		if _, err := os.Stat(certFile); os.IsNotExist(err) {

			// Certificate doesn't exist, obtain it
			m.logger.Infof("Certificate for %s doesn't exist, obtaining new certificate", domain)
			m.obtainCertificate(domain, data.email)
			continue
		}

		// Load cert to check expiry
		cert, err := tls.LoadX509KeyPair(
			filepath.Join(m.config.CertDir, domain+".crt"),
			filepath.Join(m.config.CertDir, domain+".key"),
		)
		if err != nil {
			m.logger.Errorf("Failed to load certificate for %s: %v", domain, err)
			continue
		}

		// Check if certificate is about to expire (30 days threshold)
		if len(cert.Certificate) == 0 {
			m.logger.Errorf("Invalid certificate for %s", domain)
			continue
		}

		parsedCert, err := x509.ParseCertificate(cert.Certificate[0])
		if err != nil {
			m.logger.Errorf("Failed to parse certificate for %s: %v", domain, err)
			continue
		}

		// Renew if certificate expires in less than 30 days
		if time.Until(parsedCert.NotAfter) < 30*24*time.Hour {
			m.logger.Infof("Certificate for %s expires soon, renewing", domain)
			m.obtainCertificate(domain, data.email)
		}
	}
}

func (m *Manager) obtainCertificate(domain string, email string) {
	client, err := m.clientManager.LoadOrRegisterClient(email)
	if err != nil {
		m.logger.Errorf("Failed to load or register client for %s: %v", email, err)
		return
	}

	request := certificate.ObtainRequest{
		Domains: []string{domain},
		Bundle:  true,
	}

	certificates, err := client.Certificate.Obtain(request)
	if err != nil {
		m.logger.Errorf("Failed to obtain certificate for %s: %v", domain, err)
		return
	}

	// Save the certificate
	err = m.saveCertificate(domain, certificates)
	if err != nil {
		m.logger.Errorf("Failed to save certificate for %s: %v", domain, err)
		return
	}
}

func (m *Manager) saveCertificate(domain string, cert *certificate.Resource) error {
	// Save certificate
	certPath := filepath.Join(m.config.CertDir, domain+".crt")
	if err := os.WriteFile(certPath, cert.Certificate, 0644); err != nil {
		return fmt.Errorf("failed to save certificate: %w", err)
	}

	// Save private key
	keyPath := filepath.Join(m.config.CertDir, domain+".key")
	if err := os.WriteFile(keyPath, cert.PrivateKey, 0600); err != nil {
		return fmt.Errorf("failed to save private key: %w", err)
	}

	// Create combined file for HAProxy (concatenate cert and key)
	combinedPath := filepath.Join(m.config.CertDir, domain+".crt.key")
	pemContent := append(cert.Certificate, '\n')
	pemContent = append(pemContent, cert.PrivateKey...)

	if err := os.WriteFile(combinedPath, pemContent, 0600); err != nil {
		return fmt.Errorf("failed to save combined certificate: %w", err)
	}

	return nil
}
