package email

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"time"
)

const (
	defaultSMTPTimeout = 30 * time.Second
	base64LineLength   = 76
)

// smtpClient implements Email using SMTP.
type smtpClient struct {
	cfg SMTPConfig
}

// NewSMTP creates a new SMTP email client.
func NewSMTP(cfg SMTPConfig) (Email, error) {
	if cfg.Host == "" {
		return nil, fmt.Errorf("email/smtp: host is required")
	}
	if err := validateHeaderValue("host", cfg.Host); err != nil {
		return nil, err
	}
	if cfg.From == "" {
		return nil, fmt.Errorf("email/smtp: from is required")
	}
	if err := validateHeaderValue("from", cfg.From); err != nil {
		return nil, err
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultSMTPTimeout
	}
	return &smtpClient{cfg: cfg}, nil
}

// validateHeaderValue rejects CR, LF, and NUL bytes to prevent SMTP/MIME
// header injection.
func validateHeaderValue(field, value string) error {
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("email/smtp: invalid %s: header value must not contain CR, LF, or NUL", field)
	}
	return nil
}

func validateSendRequest(from string, req *SendRequest) error {
	if err := validateHeaderValue("from", from); err != nil {
		return err
	}
	for _, addr := range req.To {
		if err := validateHeaderValue("to", addr); err != nil {
			return err
		}
	}
	for _, addr := range req.Cc {
		if err := validateHeaderValue("cc", addr); err != nil {
			return err
		}
	}
	for _, addr := range req.Bcc {
		if err := validateHeaderValue("bcc", addr); err != nil {
			return err
		}
	}
	if req.ReplyTo != "" {
		if err := validateHeaderValue("reply_to", req.ReplyTo); err != nil {
			return err
		}
	}
	if err := validateHeaderValue("subject", req.Subject); err != nil {
		return err
	}
	if req.ContentType != "" {
		if err := validateHeaderValue("content_type", string(req.ContentType)); err != nil {
			return err
		}
	}
	for _, att := range req.Attachments {
		if err := validateHeaderValue("attachment filename", att.Filename); err != nil {
			return err
		}
		if att.MIMEType != "" {
			if err := validateHeaderValue("attachment mime_type", att.MIMEType); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *smtpClient) Send(ctx context.Context, req *SendRequest) error {
	if req == nil {
		return ErrInvalidRecipient
	}
	if req.TemplateID != "" {
		return ErrTemplateNotSupported
	}
	if len(req.To) == 0 {
		return ErrInvalidRecipient
	}
	if req.Subject == "" {
		return fmt.Errorf("email/smtp: subject is required for direct mode")
	}

	from := s.cfg.From
	if req.From != "" {
		from = req.From
	}
	if err := validateSendRequest(from, req); err != nil {
		return err
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.cfg.Timeout)
		defer cancel()
	}

	msg := s.buildMessage(from, req)
	recipients := s.collectRecipients(req)
	addr := net.JoinHostPort(s.cfg.Host, fmt.Sprintf("%d", s.cfg.Port))

	var auth smtp.Auth
	if s.cfg.Username != "" {
		auth = smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)
	}

	return s.sendSMTP(ctx, addr, auth, from, recipients, msg)
}

func (s *smtpClient) Ping(ctx context.Context) error {
	addr := net.JoinHostPort(s.cfg.Host, fmt.Sprintf("%d", s.cfg.Port))
	d := net.Dialer{Timeout: 5 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("email/smtp: ping: %w", err)
	}
	return conn.Close()
}

// sendSMTP dials the SMTP server with context cancellation and deadline
// enforcement, supporting both direct TLS (port 465) and STARTTLS (port 587).
func (s *smtpClient) sendSMTP(ctx context.Context, addr string, auth smtp.Auth, from string, to []string, msg []byte) error {
	tlsConfig := &tls.Config{
		ServerName: s.cfg.Host,
		MinVersion: tls.VersionTLS12,
	}
	dialer := &net.Dialer{Timeout: s.cfg.Timeout}

	var (
		conn net.Conn
		err  error
	)
	if s.cfg.TLS {
		tlsDialer := &tls.Dialer{NetDialer: dialer, Config: tlsConfig}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("email/smtp: tls dial: %w", err)
		}
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return fmt.Errorf("email/smtp: dial: %w", err)
		}
	}
	defer func() { _ = conn.Close() }()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// Interrupt any blocked SMTP I/O immediately if ctx is cancelled.
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stopCancel()

	client, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		return fmt.Errorf("email/smtp: new client: %w", err)
	}
	defer func() { _ = client.Close() }()

	if !s.cfg.TLS {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err = client.StartTLS(tlsConfig); err != nil {
				return fmt.Errorf("email/smtp: starttls: %w", err)
			}
		}
	}

	if auth != nil {
		if err = client.Auth(auth); err != nil {
			return fmt.Errorf("email/smtp: auth: %w", err)
		}
	}
	envelopeFrom, err := extractEnvelopeAddress(from)
	if err != nil {
		return fmt.Errorf("email/smtp: invalid from address: %w", err)
	}
	envelopeTo := make([]string, 0, len(to))
	for _, rcpt := range to {
		addrOnly, perr := extractEnvelopeAddress(rcpt)
		if perr != nil {
			return fmt.Errorf("email/smtp: invalid recipient %q: %w", rcpt, perr)
		}
		envelopeTo = append(envelopeTo, addrOnly)
	}

	if err = client.Mail(envelopeFrom); err != nil {
		return fmt.Errorf("email/smtp: mail from: %w", err)
	}
	for _, rcpt := range envelopeTo {
		if err = client.Rcpt(rcpt); err != nil {
			return fmt.Errorf("email/smtp: rcpt %q: %w", rcpt, err)
		}
	}

	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("email/smtp: data: %w", err)
	}
	if _, err = w.Write(msg); err != nil {
		return fmt.Errorf("email/smtp: write: %w", err)
	}
	if err = w.Close(); err != nil {
		return fmt.Errorf("email/smtp: close data: %w", err)
	}

	return client.Quit()
}

// collectRecipients merges To, Cc, and Bcc into a single slice.
func (s *smtpClient) collectRecipients(req *SendRequest) []string {
	recipients := make([]string, 0, len(req.To)+len(req.Cc)+len(req.Bcc))
	recipients = append(recipients, req.To...)
	recipients = append(recipients, req.Cc...)
	recipients = append(recipients, req.Bcc...)
	return recipients
}

// extractEnvelopeAddress returns the bare RFC 5321 address (e.g.
// "noreply@example.com") from either a bare address or a display-name address
// ("Atlas <noreply@example.com>") for SMTP MAIL FROM / RCPT TO commands.
func extractEnvelopeAddress(raw string) (string, error) {
	parsed, err := mail.ParseAddress(raw)
	if err != nil {
		return "", err
	}
	return parsed.Address, nil
}

// writeWrappedBase64 encodes data as base64 wrapped at 76-character CRLF lines
// per RFC 2045 §6.8 so large bodies and attachments never violate RFC 5322's
// 998-octet line limit.
func writeWrappedBase64(dst *bytes.Buffer, data []byte) {
	encoded := base64.StdEncoding.EncodeToString(data)
	for len(encoded) > base64LineLength {
		dst.WriteString(encoded[:base64LineLength])
		dst.WriteString("\r\n")
		encoded = encoded[base64LineLength:]
	}
	if len(encoded) > 0 {
		dst.WriteString(encoded)
		dst.WriteString("\r\n")
	}
}

func formatBase64Wrapped(data []byte) []byte {
	var b bytes.Buffer
	writeWrappedBase64(&b, data)
	return b.Bytes()
}

// formatAttachmentDisposition formats a Content-Disposition header using
// RFC 6266 / RFC 2231 encoding so non-ASCII filenames (e.g. UTF-8) are handled
// properly by mail clients.
func formatAttachmentDisposition(filename string) string {
	if filename == "" {
		return "attachment"
	}
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": filename}); v != "" {
		return v
	}
	return fmt.Sprintf("attachment; filename=%q", filename)
}

// encodeHeader encodes a header value using RFC 2047 if it contains non-ASCII characters.
// QEncoding returns the value unchanged for pure ASCII strings.
func encodeHeader(value string) string {
	return mime.QEncoding.Encode("UTF-8", value)
}

// buildMessage constructs the full MIME message.
func (s *smtpClient) buildMessage(from string, req *SendRequest) []byte {
	var buf bytes.Buffer

	// Headers
	fmt.Fprintf(&buf, "From: %s\r\n", from)
	fmt.Fprintf(&buf, "To: %s\r\n", strings.Join(req.To, ", "))
	if len(req.Cc) > 0 {
		fmt.Fprintf(&buf, "Cc: %s\r\n", strings.Join(req.Cc, ", "))
	}
	if req.ReplyTo != "" {
		fmt.Fprintf(&buf, "Reply-To: %s\r\n", req.ReplyTo)
	}
	fmt.Fprintf(&buf, "Subject: %s\r\n", encodeHeader(req.Subject))
	fmt.Fprintf(&buf, "Date: %s\r\n", time.Now().UTC().Format(time.RFC1123Z))
	fmt.Fprintf(&buf, "Message-ID: <%d@%s>\r\n", time.Now().UnixNano(), s.cfg.Host)
	buf.WriteString("MIME-Version: 1.0\r\n")

	contentType := string(req.ContentType)
	if contentType == "" {
		contentType = string(ContentTypeHTML)
	}

	if len(req.Attachments) == 0 {
		// Simple message without attachments.
		fmt.Fprintf(&buf, "Content-Type: %s; charset=UTF-8\r\n", contentType)
		buf.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		writeWrappedBase64(&buf, []byte(req.Body))
	} else {
		// Multipart message with attachments.
		writer := multipart.NewWriter(&buf)
		fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%s\r\n\r\n", writer.Boundary())

		// Body part
		bodyHeader := make(textproto.MIMEHeader)
		bodyHeader.Set("Content-Type", fmt.Sprintf("%s; charset=UTF-8", contentType))
		bodyHeader.Set("Content-Transfer-Encoding", "base64")
		bodyPart, _ := writer.CreatePart(bodyHeader)
		_, _ = bodyPart.Write(formatBase64Wrapped([]byte(req.Body)))

		// Attachment parts
		for _, att := range req.Attachments {
			attHeader := make(textproto.MIMEHeader)
			mimeType := att.MIMEType
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			attHeader.Set("Content-Type", mimeType)
			attHeader.Set("Content-Transfer-Encoding", "base64")
			attHeader.Set("Content-Disposition", formatAttachmentDisposition(att.Filename))
			attPart, _ := writer.CreatePart(attHeader)
			_, _ = attPart.Write(formatBase64Wrapped(att.Content))
		}

		_ = writer.Close()
	}

	return buf.Bytes()
}
