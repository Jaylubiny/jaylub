package email

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const MailboxDomain = "jaylub.com"

const (
	// A single attachment may be up to 25 MiB. The total leaves room for a
	// 25 MiB file plus inline images such as logos.
	MaxIncomingAttachmentBytes       = 25 << 20
	MaxIncomingAttachmentsTotalBytes = 30 << 20
	// MaxIncomingHTMLBytes bounds the stored HTML body of one email.
	MaxIncomingHTMLBytes   = 5 << 20
	MaxIncomingAttachments = 10
)

var (
	ErrNotFound           = errors.New("email not found")
	ErrInvalidFolder      = errors.New("invalid mailbox folder")
	ErrInvalidAttachment  = errors.New("invalid email attachment")
	ErrAttachmentTooLarge = errors.New("email attachment exceeds the size limit")
	ErrTooManyAttachments = errors.New("too many email attachments")
	ErrHTMLTooLarge       = errors.New("email HTML body exceeds the size limit")
)

type EmailAttachment struct {
	ID       int64  `json:"id"`
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
	MIMEType string `json:"mimeType"`
	URL      string `json:"url"`
	Inline   bool   `json:"inline"`
}

type IncomingAttachment struct {
	Filename  string
	MIMEType  string
	Size      int64
	Data      []byte
	ContentID string
	Inline    bool
}

// IncomingMessage is a received email. Text is the plain-text body and HTML
// the raw (unsanitized) HTML body; either may be empty.
type IncomingMessage struct {
	Sender      string
	Recipient   string
	Subject     string
	Text        string
	HTML        string
	Attachments []IncomingAttachment
}

type Email struct {
	ID             int64             `json:"id"`
	Sender         string            `json:"sender"`
	Recipient      string            `json:"recipient"`
	Subject        string            `json:"subject"`
	Body           string            `json:"body"`
	Timestamp      string            `json:"timestamp"`
	Folder         string            `json:"folder"`
	Read           bool              `json:"read"`
	PreviousFolder string            `json:"previous_folder,omitempty"`
	HasHTML        bool              `json:"has_html"`
	Attachments    []EmailAttachment `json:"attachments,omitempty"`
}

func MailboxAddress(username string) string {
	return strings.ToLower(strings.TrimSpace(username)) + "@" + MailboxDomain
}

type Sender interface {
	Send(from, to, subject, body string) error
}

// OutgoingAttachment is a file attached to an email being sent. Open is
// called once per send and must return the file's full contents.
type OutgoingAttachment struct {
	Filename string
	MIMEType string
	Size     int64
	Open     func() (io.ReadCloser, error)
}

// AttachmentSender is a Sender that can also send attachments.
type AttachmentSender interface {
	SendWithAttachments(from, to, subject, body string, attachments []OutgoingAttachment) error
}

// OutgoingFile is an uploaded file the user wants to attach.
type OutgoingFile struct {
	Filename string
	MIMEType string
	Reader   io.Reader
}

const (
	// Resend accepts 40 MB per email after base64 encoding, which grows files
	// by 4/3; 25 MiB of attachments stays comfortably below that.
	MaxOutgoingAttachments           = 10
	MaxOutgoingAttachmentsTotalBytes = 25 << 20
)

type Service struct {
	db            *sql.DB
	sender        Sender
	resendAPIKey  string
	resendClient  *http.Client
	resendAPIBase string
	inboundMu     sync.Mutex
	webhookSecret string
	attachmentDir string
}

func New(dbPath, resendAPIKey, _ string, webhookSecret string) (*Service, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0755); err != nil {
		return nil, err
	}

	// Normal requests wait up to 5 s for another connection's lock.
	db, err := sql.Open("sqlite3", "file:"+dbPath+"?_busy_timeout=5000")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Upgrading an older database at startup needs a write lock, so give a
	// previous server instance or an admin tool longer to let go of it.
	if _, err := db.Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", startupBusyTimeout.Milliseconds())); err != nil {
		_ = db.Close()
		return nil, lockedDatabaseError(dbPath, err)
	}

	resendClient := &http.Client{Timeout: 20 * time.Second}
	// Uploading up to ~34 MB of base64 attachments needs more time.
	sendClient := &http.Client{Timeout: 4 * time.Minute}
	service := &Service{
		db:            db,
		sender:        resendSender{apiKey: resendAPIKey, client: sendClient},
		resendAPIKey:  resendAPIKey,
		resendClient:  resendClient,
		resendAPIBase: "https://api.resend.com",
		webhookSecret: webhookSecret,
		attachmentDir: filepath.Join(filepath.Dir(dbPath), "email-attachments"),
	}
	if err := os.MkdirAll(service.attachmentDir, 0700); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create email attachment storage: %w", err)
	}
	if err := os.Chmod(service.attachmentDir, 0700); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("secure email attachment storage: %w", err)
	}
	if err := service.initSchema(); err != nil {
		_ = db.Close()
		return nil, lockedDatabaseError(dbPath, err)
	}
	if err := os.Chmod(dbPath, 0600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("secure email database permissions: %w", err)
	}
	deleted, err := service.PurgeExpiredEmails()
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("purge expired email during startup: %w", lockedDatabaseError(dbPath, err))
	}
	if _, err := db.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if deleted > 0 {
		log.Printf("email retention cleanup permanently deleted %d expired messages during startup", deleted)
	}
	return service, nil
}

// startupBusyTimeout is how long startup waits for another process's lock.
var startupBusyTimeout = 30 * time.Second

// lockedDatabaseError explains the usual causes when SQLite reports a lock.
func lockedDatabaseError(dbPath string, err error) error {
	if err == nil || !strings.Contains(err.Error(), "database is locked") {
		return err
	}
	return fmt.Errorf("%s is locked by another process (%w). Make sure no other Jaylub server is running "+
		"(systemctl status jaylub; pgrep -af jaylub-server), close any SQLite tool that has the file open "+
		"(sudo fuser -v %s), and keep internal/database on a local disk, not a network share", dbPath, err, dbPath)
}

func NewWithSender(dbPath string, sender Sender, webhookSecret string) (*Service, error) {
	service, err := New(dbPath, "", "", webhookSecret)
	if err != nil {
		return nil, err
	}
	service.sender = sender
	return service, nil
}

func (s *Service) Close() error {
	return s.db.Close()
}

func (s *Service) initSchema() error {
	if _, err := s.db.Exec(`
		CREATE TABLE IF NOT EXISTS emails (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			sender TEXT NOT NULL,
			recipient TEXT NOT NULL,
			subject TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			timestamp DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			folder TEXT NOT NULL DEFAULT 'inbox',
			is_read INTEGER NOT NULL DEFAULT 0,
			previous_folder TEXT
		)
	`); err != nil {
		return err
	}

	for _, column := range []struct {
		name       string
		definition string
	}{
		{"folder", "TEXT NOT NULL DEFAULT 'inbox'"},
		{"is_read", "INTEGER NOT NULL DEFAULT 0"},
		{"previous_folder", "TEXT"},
		// Raw HTML body; "body" keeps holding the plain-text version.
		{"html_body", "TEXT NOT NULL DEFAULT ''"},
	} {
		if err := s.addColumnIfMissing("emails", column.name, column.definition); err != nil {
			return err
		}
	}

	_, err := s.db.Exec(`
		CREATE INDEX IF NOT EXISTS idx_emails_recipient_folder ON emails(recipient, folder, timestamp DESC);
		CREATE INDEX IF NOT EXISTS idx_emails_sender_folder ON emails(sender, folder, timestamp DESC);
		CREATE INDEX IF NOT EXISTS idx_emails_timestamp ON emails(timestamp);
		CREATE TABLE IF NOT EXISTS email_attachments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			email_id INTEGER NOT NULL,
			filename TEXT NOT NULL,
			storage_path TEXT NOT NULL UNIQUE,
			file_size INTEGER NOT NULL,
			mime_type TEXT NOT NULL,
			FOREIGN KEY (email_id) REFERENCES emails(id) ON DELETE CASCADE
		);
		CREATE INDEX IF NOT EXISTS idx_email_attachments_email_id ON email_attachments(email_id);
		CREATE TABLE IF NOT EXISTS inbound_email_receipts (
			provider_email_id TEXT PRIMARY KEY,
			processed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		return err
	}
	for _, column := range []struct {
		name       string
		definition string
	}{
		// Content-ID lets HTML bodies show inline images (cid: links).
		{"content_id", "TEXT NOT NULL DEFAULT ''"},
		{"is_inline", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if err := s.addColumnIfMissing("email_attachments", column.name, column.definition); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) PurgeExpiredEmails() (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("begin expired email cleanup: %w", err)
	}
	defer tx.Rollback()

	paths, err := attachmentPathsForExpiredEmails(tx)
	if err != nil {
		return 0, fmt.Errorf("list expired email attachments: %w", err)
	}
	if _, err := tx.Exec(`
		DELETE FROM email_attachments
		WHERE email_id IN (SELECT id FROM emails WHERE timestamp < datetime('now', '-29 days'))
	`); err != nil {
		return 0, fmt.Errorf("delete expired email attachments: %w", err)
	}
	result, err := tx.Exec(`
		DELETE FROM emails
		WHERE timestamp < datetime('now', '-29 days')
	`)
	if err != nil {
		return 0, fmt.Errorf("delete emails older than 29 days: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count deleted expired emails: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit expired email cleanup: %w", err)
	}
	if err := s.removeStoredAttachments(paths); err != nil {
		return deleted, err
	}
	return deleted, nil
}

func attachmentPathsForExpiredEmails(tx *sql.Tx) ([]string, error) {
	rows, err := tx.Query(`
		SELECT storage_path
		FROM email_attachments
		WHERE email_id IN (SELECT id FROM emails WHERE timestamp < datetime('now', '-29 days'))
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

func (s *Service) removeStoredAttachments(paths []string) error {
	for _, path := range paths {
		if filepath.Base(path) != path || path == "." || path == "" {
			return errors.New("invalid attachment storage path during cleanup")
		}
		if err := os.Remove(filepath.Join(s.attachmentDir, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove stored email attachment: %w", err)
		}
	}
	return nil
}

func (s *Service) addColumnIfMissing(table, name, definition string) error {
	rows, err := s.db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notNull, primaryKey int
		var columnName, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &columnName, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = rows.Close()
			return err
		}
		if columnName == name {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	_, err = s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, name, definition))
	return err
}

func (s *Service) SaveIncoming(sender, recipient, subject, body string) error {
	return s.SaveIncomingWithAttachments(sender, recipient, subject, body, nil)
}

func (s *Service) SaveIncomingWithAttachments(sender, recipient, subject, body string, attachments []IncomingAttachment) error {
	return s.SaveIncomingMessage(IncomingMessage{
		Sender: sender, Recipient: recipient, Subject: subject, Text: body, Attachments: attachments,
	})
}

// plainTextBody returns the text stored in the "body" column: the plain-text
// part, or a text rendering of the HTML when the email has no text part.
func plainTextBody(text, htmlBody string) string {
	if strings.TrimSpace(text) != "" || strings.TrimSpace(htmlBody) == "" {
		return text
	}
	return HTMLToText(htmlBody)
}

func (s *Service) SaveIncomingMessage(message IncomingMessage) error {
	sender, recipient, subject := message.Sender, message.Recipient, message.Subject
	attachments := message.Attachments
	if len(message.HTML) > MaxIncomingHTMLBytes {
		return ErrHTMLTooLarge
	}
	body := plainTextBody(message.Text, message.HTML)
	if len(attachments) > MaxIncomingAttachments {
		return ErrTooManyAttachments
	}
	totalSize := int64(0)
	for _, attachment := range attachments {
		if attachment.Filename == "" || attachment.Size != int64(len(attachment.Data)) || attachment.Size < 0 {
			return ErrInvalidAttachment
		}
		if attachment.Size > MaxIncomingAttachmentBytes {
			return ErrAttachmentTooLarge
		}
		totalSize += attachment.Size
		if totalSize > MaxIncomingAttachmentsTotalBytes {
			return ErrAttachmentTooLarge
		}
	}

	storedPaths := make([]string, 0, len(attachments))
	cleanup := func() {
		for _, path := range storedPaths {
			if err := os.Remove(filepath.Join(s.attachmentDir, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("remove incomplete email attachment %q: %v", path, err)
			}
		}
	}
	for _, attachment := range attachments {
		path, err := s.storeAttachment(attachment.Data)
		if err != nil {
			cleanup()
			return fmt.Errorf("store email attachment: %w", err)
		}
		storedPaths = append(storedPaths, path)
	}

	tx, err := s.db.Begin()
	if err != nil {
		cleanup()
		return fmt.Errorf("begin incoming email save: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.Exec(`
		INSERT INTO emails (sender, recipient, subject, body, html_body, folder, is_read)
		VALUES (?, ?, ?, ?, ?, 'inbox', 0)
	`, strings.TrimSpace(sender), normalizeRecipient(recipient), subject, body, message.HTML)
	if err != nil {
		cleanup()
		return err
	}
	emailID, err := result.LastInsertId()
	if err != nil {
		cleanup()
		return err
	}
	for i, attachment := range attachments {
		if _, err := tx.Exec(`
			INSERT INTO email_attachments (email_id, filename, storage_path, file_size, mime_type, content_id, is_inline)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, emailID, attachment.Filename, storedPaths[i], attachment.Size, attachment.MIMEType,
			normalizeContentID(attachment.ContentID), attachment.Inline); err != nil {
			cleanup()
			return fmt.Errorf("save email attachment metadata: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		cleanup()
		return fmt.Errorf("commit incoming email: %w", err)
	}
	return nil
}

// normalizeRecipient stores a bare, lower-case address when the recipient
// parses as one (e.g. "Name <User@jaylub.com>"), so mailbox lookups match it.
func normalizeRecipient(recipient string) string {
	recipient = strings.TrimSpace(recipient)
	address, err := mail.ParseAddress(recipient)
	if err != nil || !strings.HasSuffix(strings.ToLower(address.Address), "@"+MailboxDomain) {
		return recipient
	}
	return strings.ToLower(address.Address)
}

func (s *Service) storeAttachment(data []byte) (string, error) {
	path, _, err := s.storeAttachmentFrom(bytes.NewReader(data))
	return path, err
}

// storeAttachmentFrom streams r into a new private file in the attachment
// directory and returns its storage name and size.
func (s *Service) storeAttachmentFrom(r io.Reader) (string, int64, error) {
	var randomName [16]byte
	if _, err := rand.Read(randomName[:]); err != nil {
		return "", 0, fmt.Errorf("generate attachment storage name: %w", err)
	}
	storagePath := hex.EncodeToString(randomName[:])

	temp, err := os.CreateTemp(s.attachmentDir, ".incoming-*.tmp")
	if err != nil {
		return "", 0, err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err := temp.Chmod(0600); err != nil {
		_ = temp.Close()
		return "", 0, err
	}
	written, err := io.Copy(temp, r)
	if err != nil {
		_ = temp.Close()
		return "", 0, err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return "", 0, err
	}
	if err := temp.Close(); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tempPath, filepath.Join(s.attachmentDir, storagePath)); err != nil {
		return "", 0, err
	}
	return storagePath, written, nil
}

func (s *Service) GetMailboxEmails(owner, folder string) ([]Email, error) {
	if folder != "inbox" && folder != "sent" && folder != "trash" {
		return nil, ErrInvalidFolder
	}

	rows, err := s.db.Query(`
		SELECT id, sender, recipient, subject, body, timestamp, folder, is_read, COALESCE(previous_folder, ''),
			html_body != ''
		FROM emails
		WHERE folder = ?
			AND (
				(CASE WHEN folder = 'sent' OR (folder = 'trash' AND previous_folder = 'sent')
					THEN lower(sender) ELSE lower(recipient) END) = lower(?)
			)
		ORDER BY timestamp DESC, id DESC
	`, folder, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	emails := make([]Email, 0)
	for rows.Next() {
		var e Email
		var read int
		if err := rows.Scan(&e.ID, &e.Sender, &e.Recipient, &e.Subject, &e.Body, &e.Timestamp, &e.Folder, &read, &e.PreviousFolder, &e.HasHTML); err != nil {
			return nil, err
		}
		e.Read = read != 0
		emails = append(emails, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range emails {
		attachments, err := s.emailAttachments(emails[i].ID)
		if err != nil {
			return nil, err
		}
		emails[i].Attachments = attachments
	}
	return emails, nil
}

func (s *Service) emailAttachments(emailID int64) ([]EmailAttachment, error) {
	rows, err := s.db.Query(`
		SELECT id, filename, file_size, mime_type, is_inline
		FROM email_attachments
		WHERE email_id = ?
		ORDER BY id
	`, emailID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	attachments := make([]EmailAttachment, 0)
	for rows.Next() {
		var attachment EmailAttachment
		if err := rows.Scan(&attachment.ID, &attachment.Filename, &attachment.Size, &attachment.MIMEType, &attachment.Inline); err != nil {
			return nil, err
		}
		attachment.URL = fmt.Sprintf("/api/emails/attachments/%d", attachment.ID)
		attachments = append(attachments, attachment)
	}
	return attachments, rows.Err()
}

func (s *Service) AttachmentForMailbox(owner string, id int64) (EmailAttachment, string, error) {
	var attachment EmailAttachment
	var storagePath string
	err := s.db.QueryRow(`
		SELECT a.id, a.filename, a.file_size, a.mime_type, a.storage_path
		FROM email_attachments a
		JOIN emails e ON e.id = a.email_id
		WHERE a.id = ? AND (
			(CASE WHEN e.folder = 'sent' OR (e.folder = 'trash' AND e.previous_folder = 'sent')
				THEN lower(e.sender) ELSE lower(e.recipient) END) = lower(?)
		)
	`, id, owner).Scan(&attachment.ID, &attachment.Filename, &attachment.Size, &attachment.MIMEType, &storagePath)
	if errors.Is(err, sql.ErrNoRows) {
		return EmailAttachment{}, "", ErrNotFound
	}
	if err != nil {
		return EmailAttachment{}, "", err
	}
	if filepath.Base(storagePath) != storagePath || storagePath == "." || storagePath == "" {
		return EmailAttachment{}, "", errors.New("invalid attachment storage path")
	}
	return attachment, filepath.Join(s.attachmentDir, storagePath), nil
}

// MailboxEmailHTML returns the sanitized HTML body of one email the owner may
// read, with its cid: images embedded. ErrNotFound covers both a missing email
// and one that belongs to another mailbox, and an email without HTML.
func (s *Service) MailboxEmailHTML(owner string, id int64) (SanitizedEmail, error) {
	var htmlBody string
	err := s.db.QueryRow(`
		SELECT html_body FROM emails
		WHERE id = ? AND (
			(CASE WHEN folder = 'sent' OR (folder = 'trash' AND previous_folder = 'sent')
				THEN lower(sender) ELSE lower(recipient) END) = lower(?)
		)
	`, id, owner).Scan(&htmlBody)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && strings.TrimSpace(htmlBody) == "") {
		return SanitizedEmail{}, ErrNotFound
	}
	if err != nil {
		return SanitizedEmail{}, err
	}

	rows, err := s.db.Query(`
		SELECT content_id, mime_type, storage_path, file_size
		FROM email_attachments
		WHERE email_id = ? AND content_id != ''
		ORDER BY id
	`, id)
	if err != nil {
		return SanitizedEmail{}, err
	}
	type inlineRef struct {
		contentID, mimeType, storagePath string
		size                             int64
	}
	var refs []inlineRef
	for rows.Next() {
		var ref inlineRef
		if err := rows.Scan(&ref.contentID, &ref.mimeType, &ref.storagePath, &ref.size); err != nil {
			_ = rows.Close()
			return SanitizedEmail{}, err
		}
		refs = append(refs, ref)
	}
	if err := rows.Close(); err != nil {
		return SanitizedEmail{}, err
	}

	var inline []InlineImage
	for _, ref := range refs {
		if !safeInlineImageType(ref.mimeType) || ref.size > maxInlineImageBytes ||
			filepath.Base(ref.storagePath) != ref.storagePath || ref.storagePath == "." || ref.storagePath == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.attachmentDir, ref.storagePath))
		if err != nil {
			log.Printf("read inline email image for email %d: %v", id, err)
			continue
		}
		inline = append(inline, InlineImage{ContentID: ref.contentID, MIMEType: ref.mimeType, Data: data})
	}
	return SanitizeEmailHTML(htmlBody, inline), nil
}

// MailStats summarizes the stored mail for the admin dashboard.
type MailStats struct {
	Inbox, Sent, Trash  int
	Attachments         int
	AttachmentBytes     int64
	ReceivedLast24Hours int
}

// Stats counts stored emails and attachments.
func (s *Service) Stats() (MailStats, error) {
	var stats MailStats
	err := s.db.QueryRow(`
		SELECT
			COUNT(CASE WHEN folder = 'inbox' THEN 1 END),
			COUNT(CASE WHEN folder = 'sent' THEN 1 END),
			COUNT(CASE WHEN folder = 'trash' THEN 1 END),
			COUNT(CASE WHEN folder = 'inbox' AND julianday(timestamp) > julianday('now', '-1 day') THEN 1 END)
		FROM emails
	`).Scan(&stats.Inbox, &stats.Sent, &stats.Trash, &stats.ReceivedLast24Hours)
	if err != nil {
		return stats, err
	}
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(file_size), 0) FROM email_attachments`).
		Scan(&stats.Attachments, &stats.AttachmentBytes)
	return stats, err
}

// SendEmailWithAttachments sends an email with files and records it, with
// its attachments, in the sender's Sent folder.
func (s *Service) SendEmailWithAttachments(from, to, subject, body string, files []OutgoingFile) error {
	if len(files) == 0 {
		return s.SendEmail(from, to, subject, body)
	}
	if len(files) > MaxOutgoingAttachments {
		return ErrTooManyAttachments
	}
	sender, ok := s.sender.(AttachmentSender)
	if !ok || sender == nil {
		return errors.New("email sender does not support attachments")
	}

	type stored struct {
		file OutgoingFile
		path string
		size int64
	}
	var storedFiles []stored
	cleanup := func() {
		for _, file := range storedFiles {
			if err := os.Remove(filepath.Join(s.attachmentDir, file.path)); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("remove unsent email attachment %q: %v", file.path, err)
			}
		}
	}
	remaining := int64(MaxOutgoingAttachmentsTotalBytes)
	for _, file := range files {
		path, size, err := s.storeAttachmentFrom(io.LimitReader(file.Reader, remaining+1))
		if err != nil {
			cleanup()
			return fmt.Errorf("store outgoing attachment: %w", err)
		}
		storedFiles = append(storedFiles, stored{file: file, path: path, size: size})
		if size > remaining {
			cleanup()
			return ErrAttachmentTooLarge
		}
		if size == 0 {
			cleanup()
			return ErrInvalidAttachment
		}
		remaining -= size
	}

	outgoing := make([]OutgoingAttachment, len(storedFiles))
	for i, file := range storedFiles {
		path := filepath.Join(s.attachmentDir, file.path)
		outgoing[i] = OutgoingAttachment{
			Filename: file.file.Filename,
			MIMEType: file.file.MIMEType,
			Size:     file.size,
			Open:     func() (io.ReadCloser, error) { return os.Open(path) },
		}
	}
	if err := sender.SendWithAttachments(from, to, subject, body, outgoing); err != nil {
		cleanup()
		return err
	}

	tx, err := s.db.Begin()
	if err != nil {
		cleanup()
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec(`
		INSERT INTO emails (sender, recipient, subject, body, folder, is_read)
		VALUES (?, ?, ?, ?, 'sent', 1)
	`, from, to, subject, body)
	if err != nil {
		cleanup()
		return err
	}
	emailID, err := result.LastInsertId()
	if err != nil {
		cleanup()
		return err
	}
	for _, file := range storedFiles {
		if _, err := tx.Exec(`
			INSERT INTO email_attachments (email_id, filename, storage_path, file_size, mime_type)
			VALUES (?, ?, ?, ?, ?)
		`, emailID, file.file.Filename, file.path, file.size, file.file.MIMEType); err != nil {
			cleanup()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		cleanup()
		return err
	}
	return nil
}

func (s *Service) SendEmail(from, to, subject, body string) error {
	if s.sender == nil {
		return errors.New("email sender is not configured")
	}
	if err := s.sender.Send(from, to, subject, body); err != nil {
		return err
	}
	_, err := s.db.Exec(`
		INSERT INTO emails (sender, recipient, subject, body, folder, is_read)
		VALUES (?, ?, ?, ?, 'sent', 1)
	`, from, to, subject, body)
	return err
}

func (s *Service) MarkRead(owner string, id int64, read bool) error {
	result, err := s.db.Exec(`
		UPDATE emails SET is_read = ?
		WHERE id = ? AND (
			(CASE WHEN folder = 'sent' OR (folder = 'trash' AND previous_folder = 'sent')
				THEN lower(sender) ELSE lower(recipient) END) = lower(?)
		)
	`, read, id, owner)
	return affected(result, err)
}

func (s *Service) MoveToTrash(owner string, id int64) error {
	result, err := s.db.Exec(`
		UPDATE emails
		SET previous_folder = folder, folder = 'trash'
		WHERE id = ? AND folder IN ('inbox', 'sent')
			AND (CASE WHEN folder = 'sent' THEN lower(sender) ELSE lower(recipient) END) = lower(?)
	`, id, owner)
	return affected(result, err)
}

func (s *Service) Restore(owner string, id int64) error {
	result, err := s.db.Exec(`
		UPDATE emails
		SET folder = COALESCE(NULLIF(previous_folder, ''), 'inbox'), previous_folder = NULL
		WHERE id = ? AND folder = 'trash'
			AND (CASE WHEN previous_folder = 'sent' THEN lower(sender) ELSE lower(recipient) END) = lower(?)
	`, id, owner)
	return affected(result, err)
}

func (s *Service) DeleteFromTrash(owner string, id int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var emailID int64
	err = tx.QueryRow(`
		SELECT id FROM emails
		WHERE id = ? AND folder = 'trash'
			AND (CASE WHEN previous_folder = 'sent' THEN lower(sender) ELSE lower(recipient) END) = lower(?)
	`, id, owner).Scan(&emailID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	paths, err := attachmentPathsForEmail(tx, emailID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM email_attachments WHERE email_id = ?`, emailID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM emails WHERE id = ?`, emailID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.removeStoredAttachments(paths)
}

func attachmentPathsForEmail(tx *sql.Tx, emailID int64) ([]string, error) {
	rows, err := tx.Query(`SELECT storage_path FROM email_attachments WHERE email_id = ?`, emailID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

func affected(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Service) ValidateSecret(secret string) bool {
	return s.webhookSecret != "" && hmac.Equal([]byte(s.webhookSecret), []byte(secret))
}

func (s *Service) ValidateResendWebhook(body []byte, headers http.Header) bool {
	secret := strings.TrimPrefix(s.webhookSecret, "whsec_")
	key, err := base64.StdEncoding.DecodeString(secret)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(secret)
	}
	if err != nil || len(key) == 0 {
		return false
	}

	id := headers.Get("svix-id")
	timestamp := headers.Get("svix-timestamp")
	signature := headers.Get("svix-signature")
	unixTimestamp, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || id == "" || signature == "" || time.Since(time.Unix(unixTimestamp, 0)) > 5*time.Minute ||
		time.Until(time.Unix(unixTimestamp, 0)) > 5*time.Minute {
		return false
	}

	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "%s.%s.%s", id, timestamp, body)
	expected := mac.Sum(nil)
	for _, candidate := range strings.Fields(signature) {
		version, encoded, ok := strings.Cut(candidate, ",")
		if !ok || version != "v1" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err == nil && hmac.Equal(decoded, expected) {
			return true
		}
	}
	return false
}

type resendReceivedEmail struct {
	From        string                     `json:"from"`
	To          []string                   `json:"to"`
	ReceivedFor []string                   `json:"received_for"`
	Subject     string                     `json:"subject"`
	Text        *string                    `json:"text"`
	HTML        string                     `json:"html"`
	Attachments []resendReceivedAttachment `json:"attachments"`
}

type resendReceivedAttachment struct {
	ID                 string `json:"id"`
	Filename           string `json:"filename"`
	ContentType        string `json:"content_type"`
	Size               int64  `json:"size"`
	ContentID          string `json:"content_id"`
	ContentDisposition string `json:"content_disposition"`
}

func (s *Service) SaveResendReceivedEmail(ctx context.Context, emailID string) error {
	if strings.TrimSpace(s.resendAPIKey) == "" {
		return errors.New("Resend API key is not configured for incoming email")
	}
	if emailID == "" || strings.ContainsAny(emailID, "/?#") {
		return errors.New("received email ID is invalid")
	}
	s.inboundMu.Lock()
	defer s.inboundMu.Unlock()

	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM inbound_email_receipts WHERE provider_email_id = ?`, emailID).Scan(&exists)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("check whether received email was processed: %w", err)
	}

	var received resendReceivedEmail
	if err := s.resendGET(ctx, "/emails/receiving/"+url.PathEscape(emailID), &received); err != nil {
		return fmt.Errorf("retrieve received email: %w", err)
	}
	if received.From == "" {
		return errors.New("received email has no sender")
	}
	recipients := mailboxRecipients(received.ReceivedFor, received.To)
	if len(recipients) == 0 {
		return errors.New("received email has no Jaylub mailbox recipient")
	}

	text := ""
	if received.Text != nil {
		text = *received.Text
	}
	if len(received.HTML) > MaxIncomingHTMLBytes {
		return ErrHTMLTooLarge
	}
	body := plainTextBody(text, received.HTML)
	attachments, err := s.fetchResendAttachments(ctx, emailID, received.Attachments)
	if err != nil {
		return err
	}
	return s.saveResendReceivedEmail(emailID, received.From, received.Subject, body, received.HTML, recipients, attachments)
}

func (s *Service) saveResendReceivedEmail(providerID, sender, subject, body, htmlBody string, recipients []string, attachments []IncomingAttachment) error {
	storedPaths := make([][]string, len(recipients))
	cleanup := func() {
		for _, paths := range storedPaths {
			for _, path := range paths {
				if err := os.Remove(filepath.Join(s.attachmentDir, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
					log.Printf("remove incomplete Resend attachment %q: %v", path, err)
				}
			}
		}
	}
	for i := range recipients {
		for _, attachment := range attachments {
			path, err := s.storeAttachment(attachment.Data)
			if err != nil {
				cleanup()
				return fmt.Errorf("store received email attachment: %w", err)
			}
			storedPaths[i] = append(storedPaths[i], path)
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		cleanup()
		return fmt.Errorf("begin Resend email save: %w", err)
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRow(`SELECT 1 FROM inbound_email_receipts WHERE provider_email_id = ?`, providerID).Scan(&exists)
	if err == nil {
		cleanup()
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		cleanup()
		return fmt.Errorf("check Resend email receipt: %w", err)
	}

	for recipientIndex, recipient := range recipients {
		result, err := tx.Exec(`
			INSERT INTO emails (sender, recipient, subject, body, html_body, folder, is_read)
			VALUES (?, ?, ?, ?, ?, 'inbox', 0)
		`, sender, recipient, subject, body, htmlBody)
		if err != nil {
			cleanup()
			return fmt.Errorf("save received email for %s: %w", recipient, err)
		}
		emailID, err := result.LastInsertId()
		if err != nil {
			cleanup()
			return fmt.Errorf("get received email ID for %s: %w", recipient, err)
		}
		for attachmentIndex, attachment := range attachments {
			if _, err := tx.Exec(`
				INSERT INTO email_attachments (email_id, filename, storage_path, file_size, mime_type, content_id, is_inline)
				VALUES (?, ?, ?, ?, ?, ?, ?)
			`, emailID, attachment.Filename, storedPaths[recipientIndex][attachmentIndex], attachment.Size,
				attachment.MIMEType, normalizeContentID(attachment.ContentID), attachment.Inline); err != nil {
				cleanup()
				return fmt.Errorf("save received attachment for %s: %w", recipient, err)
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO inbound_email_receipts (provider_email_id) VALUES (?)`, providerID); err != nil {
		cleanup()
		return fmt.Errorf("record processed Resend email: %w", err)
	}
	if err := tx.Commit(); err != nil {
		cleanup()
		return fmt.Errorf("commit Resend email save: %w", err)
	}
	return nil
}

func mailboxRecipients(groups ...[]string) []string {
	seen := make(map[string]struct{})
	var recipients []string
	for _, group := range groups {
		for _, rawAddress := range group {
			address, err := mail.ParseAddress(strings.TrimSpace(rawAddress))
			if err != nil {
				continue
			}
			addressValue := strings.ToLower(address.Address)
			if !strings.HasSuffix(addressValue, "@"+MailboxDomain) {
				continue
			}
			if _, ok := seen[addressValue]; ok {
				continue
			}
			seen[addressValue] = struct{}{}
			recipients = append(recipients, addressValue)
		}
	}
	return recipients
}

func (s *Service) fetchResendAttachments(ctx context.Context, emailID string, metadata []resendReceivedAttachment) ([]IncomingAttachment, error) {
	if len(metadata) > MaxIncomingAttachments {
		return nil, ErrTooManyAttachments
	}

	attachments := make([]IncomingAttachment, 0, len(metadata))
	totalSize := int64(0)
	for _, item := range metadata {
		if item.ID == "" || item.Filename == "" || item.Size < 0 {
			return nil, ErrInvalidAttachment
		}
		if item.Size > MaxIncomingAttachmentBytes || item.Size > MaxIncomingAttachmentsTotalBytes-totalSize {
			return nil, ErrAttachmentTooLarge
		}

		var details struct {
			DownloadURL string `json:"download_url"`
		}
		path := "/emails/receiving/" + url.PathEscape(emailID) + "/attachments/" + url.PathEscape(item.ID)
		if err := s.resendGET(ctx, path, &details); err != nil {
			return nil, fmt.Errorf("retrieve received email attachment: %w", err)
		}
		data, err := s.downloadResendAttachment(ctx, details.DownloadURL)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) != item.Size {
			return nil, ErrInvalidAttachment
		}
		attachments = append(attachments, IncomingAttachment{
			Filename:  item.Filename,
			MIMEType:  item.ContentType,
			Size:      int64(len(data)),
			Data:      data,
			ContentID: item.ContentID,
			Inline:    strings.EqualFold(strings.TrimSpace(item.ContentDisposition), "inline") && item.ContentID != "",
		})
		totalSize += int64(len(data))
	}
	return attachments, nil
}

func (s *Service) resendGET(ctx context.Context, path string, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.resendAPIBase, "/")+path, nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+s.resendAPIKey)
	response, err := s.resendClient.Do(request)
	if err != nil {
		return fmt.Errorf("Resend API request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("Resend API returned HTTP %d", response.StatusCode)
	}
	const maxResendResponseBytes = 36 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResendResponseBytes+1))
	if err != nil {
		return fmt.Errorf("read Resend API response: %w", err)
	}
	if len(data) > maxResendResponseBytes {
		return errors.New("Resend API response exceeds the size limit")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode Resend API response: %w", err)
	}
	return nil
}

func (s *Service) downloadResendAttachment(ctx context.Context, downloadURL string) ([]byte, error) {
	parsedURL, err := url.Parse(downloadURL)
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Hostname() != "inbound-cdn.resend.com" {
		return nil, errors.New("Resend attachment URL is invalid")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, err
	}
	response, err := s.resendClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("download received email attachment: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("attachment download returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, MaxIncomingAttachmentBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read received email attachment: %w", err)
	}
	if int64(len(data)) > MaxIncomingAttachmentBytes {
		return nil, ErrAttachmentTooLarge
	}
	return data, nil
}

type resendSender struct {
	apiKey  string
	client  *http.Client
	apiBase string
}

func (s resendSender) Send(from, to, subject, body string) error {
	return s.SendWithAttachments(from, to, subject, body, nil)
}

// SendWithAttachments posts the email to Resend. Attachments are base64
// encoded straight from disk into the request body, so even 25 MiB of files
// never sits in memory as one big JSON string.
func (s resendSender) SendWithAttachments(from, to, subject, body string, attachments []OutgoingAttachment) error {
	if strings.TrimSpace(s.apiKey) == "" {
		return errors.New("email sending is not configured")
	}
	fromAddress, err := mail.ParseAddress(from)
	if err != nil || !strings.HasSuffix(strings.ToLower(fromAddress.Address), "@"+MailboxDomain) {
		return errors.New("sender address is invalid")
	}
	toAddress, err := mail.ParseAddress(to)
	if err != nil {
		return errors.New("recipient address is invalid")
	}

	request, err := newResendSendRequest(s.baseURL(), s.apiKey, resendSendPayload{
		From: from, To: []string{toAddress.Address}, Subject: subject, Text: body,
	}, attachments)
	if err != nil {
		return err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return fmt.Errorf("email provider request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 2048))
		return &ProviderError{Status: response.StatusCode, Detail: strings.TrimSpace(string(detail))}
	}
	return nil
}

func (s resendSender) baseURL() string {
	if s.apiBase != "" {
		return strings.TrimRight(s.apiBase, "/")
	}
	return "https://api.resend.com"
}

// ProviderError is a rejection from the email provider.
type ProviderError struct {
	Status int
	Detail string
}

func (e *ProviderError) Error() string {
	if e.Detail == "" {
		return fmt.Sprintf("email provider returned HTTP %d", e.Status)
	}
	return fmt.Sprintf("email provider returned HTTP %d: %s", e.Status, e.Detail)
}

type resendSendPayload struct {
	From    string   `json:"from"`
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	Text    string   `json:"text"`
}

// newResendSendRequest builds the JSON request with an exact Content-Length;
// attachment contents are streamed and encoded as the body is read.
func newResendSendRequest(baseURL, apiKey string, payload resendSendPayload, attachments []OutgoingAttachment) (*http.Request, error) {
	head, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if len(attachments) == 0 {
		request, err := http.NewRequest(http.MethodPost, baseURL+"/emails", bytes.NewReader(head))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", "Bearer "+apiKey)
		request.Header.Set("Content-Type", "application/json")
		return request, nil
	}

	type segment struct {
		fixed      []byte
		attachment *OutgoingAttachment
	}
	var segments []segment
	length := int64(0)
	addFixed := func(data []byte) {
		segments = append(segments, segment{fixed: data})
		length += int64(len(data))
	}
	addFixed(append(head[:len(head)-1:len(head)-1], []byte(`,"attachments":[`)...))
	for i := range attachments {
		attachment := &attachments[i]
		meta, err := json.Marshal(struct {
			Filename    string `json:"filename"`
			ContentType string `json:"content_type,omitempty"`
		}{attachment.Filename, attachment.MIMEType})
		if err != nil {
			return nil, err
		}
		prefix := meta[:len(meta)-1]
		if i > 0 {
			prefix = append([]byte(","), prefix...)
		}
		addFixed(append(prefix, []byte(`,"content":"`)...))
		segments = append(segments, segment{attachment: attachment})
		length += int64(base64.StdEncoding.EncodedLen(int(attachment.Size)))
		addFixed([]byte(`"}`))
	}
	addFixed([]byte(`]}`))

	reader, writer := io.Pipe()
	go func() {
		writer.CloseWithError(func() error {
			for _, part := range segments {
				if part.attachment == nil {
					if _, err := writer.Write(part.fixed); err != nil {
						return err
					}
					continue
				}
				file, err := part.attachment.Open()
				if err != nil {
					return err
				}
				encoder := base64.NewEncoder(base64.StdEncoding, writer)
				written, err := io.Copy(encoder, file)
				_ = file.Close()
				if err != nil {
					return err
				}
				if written != part.attachment.Size {
					return fmt.Errorf("attachment %q changed size while sending", part.attachment.Filename)
				}
				if err := encoder.Close(); err != nil {
					return err
				}
			}
			return nil
		}())
	}()

	request, err := http.NewRequest(http.MethodPost, baseURL+"/emails", reader)
	if err != nil {
		reader.Close()
		return nil, err
	}
	request.ContentLength = length
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", "application/json")
	return request, nil
}
