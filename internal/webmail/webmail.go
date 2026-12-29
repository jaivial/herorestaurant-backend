// Package webmail provides short-lived, authenticated IMAP and SMTP sessions.
// Credentials must belong to trusted, operator-configured endpoints; public IP
// checks do not establish that an arbitrary mail server should receive secrets.
// Message HTML and attachments are untrusted: sanitize/sandbox before rendering
// and serve downloads as attachments. Never expose Config in API responses.
package webmail

import "errors"

type Config struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	User         string `json:"user"`
	Password     string `json:"password"`
	SMTPHost     string `json:"smtpHost"`
	SMTPPort     int    `json:"smtpPort"`
	SMTPUser     string `json:"smtpUser"`
	SMTPPassword string `json:"smtpPassword"`
	From         string `json:"from"`
	Encryption   string `json:"encryption"` // SMTP: ssl = implicit TLS, tls = mandatory STARTTLS. IMAP always uses implicit TLS.
}

type Folder struct {
	Name   string `json:"name"`
	Role   string `json:"role"`
	Unread int    `json:"unread"`
}

type Attachment struct {
	Name string `json:"name"`
	Type string `json:"type"`
	CID  string `json:"cid"`
	Size int    `json:"size"`
	Data []byte `json:"-"`
}

type Message struct {
	UID            uint32       `json:"uid"`
	From           string       `json:"from"`
	To             string       `json:"to"`
	Cc             string       `json:"cc"`
	Bcc            string       `json:"bcc"`
	ReplyTo        string       `json:"replyTo"`
	Subject        string       `json:"subject"`
	Date           string       `json:"date"`
	Preview        string       `json:"preview"`
	MessageID      string       `json:"messageId"`
	Text           string       `json:"text"`
	HTML           string       `json:"html"`
	Seen           bool         `json:"seen"`
	Starred        bool         `json:"starred"`
	HasAttachments bool         `json:"hasAttachments"`
	Attachments    []Attachment `json:"attachments"`
}

type Outgoing struct {
	To          string       `json:"to"`
	Cc          string       `json:"cc"`
	Bcc         string       `json:"bcc"`
	Subject     string       `json:"subject"`
	Text        string       `json:"text"`
	HTML        string       `json:"html"`
	InReplyTo   string       `json:"inReplyTo"`
	Attachments []Attachment `json:"attachments"`
}

var (
	// ErrSentCopy means SMTP accepted the message. Do not retry delivery.
	ErrSentCopy = errors.New("webmail: sent, but unable to save the sent copy")
	// ErrUncertain means the final SMTP or draft acknowledgement was inconclusive.
	ErrUncertain   = errors.New("webmail: submission status unknown; check before retrying")
	ErrUIDValidity = errors.New("webmail: mailbox UID validity changed; refresh the folder")
	errLimit       = errors.New("webmail: size or resource limit exceeded")
	ErrIMAPLogin   = errors.New("webmail: IMAP login failed")
	ErrSMTPLogin   = errors.New("webmail: SMTP login failed")
	errInvalid     = errors.New("webmail: invalid mail parameters")
)

const (
	maxMessage = 36 << 20 // encoded RFC 5322 bytes; also bounds decoded MIME data
	maxParts   = 256
	pageSize   = 30
)
