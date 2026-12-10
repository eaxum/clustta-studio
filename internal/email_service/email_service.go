package email_service

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"sync"

	gomail "gopkg.in/mail.v2"
)

const (
	TLSModeStartTLS = "starttls"
	TLSModeTLS      = "tls"
	TLSModeNone     = "none"
)

// Config holds SMTP delivery settings for the studio server.
type Config struct {
	Enabled  bool
	Host     string
	Port     int
	TLSMode  string
	Username string
	Password string
	From     string
	FromName string
}

var (
	mu     sync.RWMutex
	active Config
)

// Init configures the SMTP client for sending emails.
func Init(host string, port int, user, password, from string) {
	Configure(Config{
		Enabled:  strings.TrimSpace(host) != "" && strings.TrimSpace(from) != "",
		Host:     host,
		Port:     port,
		TLSMode:  TLSModeStartTLS,
		Username: user,
		Password: password,
		From:     from,
	})
}

// Configure updates the active SMTP configuration safely.
func Configure(cfg Config) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.From = strings.TrimSpace(cfg.From)
	cfg.FromName = strings.TrimSpace(cfg.FromName)
	cfg.TLSMode = NormalizeTLSMode(cfg.TLSMode)
	if cfg.Port <= 0 {
		if cfg.TLSMode == TLSModeTLS {
			cfg.Port = 465
		} else {
			cfg.Port = 587
		}
	}
	mu.Lock()
	active = cfg
	mu.Unlock()
}

// NormalizeTLSMode normalizes a TLS mode string, defaulting to starttls.
func NormalizeTLSMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case TLSModeTLS:
		return TLSModeTLS
	case TLSModeNone:
		return TLSModeNone
	default:
		return TLSModeStartTLS
	}
}

// IsConfigured reports whether active SMTP settings can send email.
func IsConfigured() bool {
	mu.RLock()
	cfg := active
	mu.RUnlock()
	return cfg.IsReady()
}

// IsReady reports whether cfg has the required fields to send mail.
func (cfg Config) IsReady() bool {
	return cfg.Enabled && strings.TrimSpace(cfg.Host) != "" && strings.TrimSpace(cfg.From) != ""
}

// SendEmail sends an email using the active SMTP configuration.
func SendEmail(subject, body, html, recipientEmail string) error {
	mu.RLock()
	cfg := active
	mu.RUnlock()
	return SendWithConfig(cfg, subject, body, html, recipientEmail)
}

// SendWithConfig sends an email using an explicit SMTP configuration.
func SendWithConfig(cfg Config, subject, body, html, recipientEmail string) error {
	if !cfg.IsReady() {
		return errors.New("SMTP mail server is not configured")
	}

	recipient := strings.TrimSpace(recipientEmail)
	if recipient == "" {
		return errors.New("recipient email is required")
	}

	message := gomail.NewMessage()
	fromHeader := cfg.From
	if cfg.FromName != "" {
		addr := mail.Address{Name: cfg.FromName, Address: cfg.From}
		fromHeader = addr.String()
	}
	message.SetHeader("From", fromHeader)
	message.SetHeader("To", recipient)
	message.SetHeader("Subject", subject)
	message.SetBody("text/plain", body)
	if strings.TrimSpace(html) != "" {
		message.AddAlternative("text/html", html)
	}

	port := cfg.Port
	if port <= 0 {
		if NormalizeTLSMode(cfg.TLSMode) == TLSModeTLS {
			port = 465
		} else {
			port = 587
		}
	}

	dialer := gomail.NewDialer(cfg.Host, port, cfg.Username, cfg.Password)
	switch NormalizeTLSMode(cfg.TLSMode) {
	case TLSModeTLS:
		dialer.SSL = true
	case TLSModeNone:
		dialer.StartTLSPolicy = gomail.NoStartTLS
	default:
		dialer.StartTLSPolicy = gomail.MandatoryStartTLS
	}

	if err := dialer.DialAndSend(message); err != nil {
		return fmt.Errorf("failed to send email: %w", err)
	}
	return nil
}
