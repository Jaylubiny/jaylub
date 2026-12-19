package handlers

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"jaylub/internal/auth"
	"jaylub/internal/email"
)

type EmailHandler struct {
	emailService *email.Service
}

func NewEmailHandler(service *email.Service) *EmailHandler {
	return &EmailHandler{emailService: service}
}

type IncomingPayload struct {
	From        string                      `json:"from"`
	To          string                      `json:"to"`
	Subject     string                      `json:"subject"`
	Text        string                      `json:"text"`
	HTML        string                      `json:"html"`
	Attachments []IncomingAttachmentPayload `json:"attachments"`
}

type IncomingAttachmentPayload struct {
	Filename  string `json:"filename"`
	MIMEType  string `json:"mimeType"`
	Size      int64  `json:"size"`
	Data      string `json:"data"`
	ContentID string `json:"contentId"`
	Inline    bool   `json:"inline"`
}

// maxWebhookBodyBytes fits the attachment limit once base64-encoded (4/3 of
// 30 MiB = 40 MiB) plus the text and HTML bodies and JSON overhead.
const maxWebhookBodyBytes = 56 << 20

func (h *EmailHandler) HandleWebhook(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodPost) {
		return
	}
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes))
	if err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			http.Error(w, "Email payload exceeds the allowed size", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid email payload", http.StatusBadRequest)
		return
	}
	if h.emailService.ValidateResendWebhook(body, r.Header) {
		var event struct {
			Type string `json:"type"`
			Data struct {
				EmailID string `json:"email_id"`
			} `json:"data"`
		}
		if err := decodeJSONPayload(body, &event, false); err != nil {
			http.Error(w, "Invalid email event", http.StatusBadRequest)
			return
		}
		if event.Type != "email.received" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if event.Data.EmailID == "" {
			http.Error(w, "Received email ID is required", http.StatusBadRequest)
			return
		}
		if err := h.emailService.SaveResendReceivedEmail(r.Context(), event.Data.EmailID); err != nil {
			log.Printf("process Resend inbound email: %v", err)
			http.Error(w, "Unable to save incoming email", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		return
	}
	if !h.emailService.ValidateSecret(r.Header.Get("X-Secret-Auth")) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var payload IncomingPayload
	if err := decodeJSONPayload(body, &payload, true); err != nil {
		http.Error(w, "Invalid email payload", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(payload.From) == "" || strings.TrimSpace(payload.To) == "" {
		http.Error(w, "Sender and recipient are required", http.StatusBadRequest)
		return
	}
	if len(payload.Attachments) > email.MaxIncomingAttachments {
		http.Error(w, "Too many email attachments", http.StatusRequestEntityTooLarge)
		return
	}
	attachments := make([]email.IncomingAttachment, 0, len(payload.Attachments))
	totalSize := int64(0)
	for _, incoming := range payload.Attachments {
		filename, ok := safeAttachmentFilename(incoming.Filename)
		if !ok || incoming.Size < 0 {
			http.Error(w, "Invalid email attachment metadata", http.StatusBadRequest)
			return
		}
		if incoming.Size > email.MaxIncomingAttachmentBytes {
			http.Error(w, "Email attachments must be 25 MiB or smaller", http.StatusRequestEntityTooLarge)
			return
		}
		if incoming.Size > email.MaxIncomingAttachmentsTotalBytes-totalSize {
			http.Error(w, "Email attachments exceed the 30 MiB total limit", http.StatusRequestEntityTooLarge)
			return
		}
		data, err := base64.StdEncoding.Strict().DecodeString(incoming.Data)
		if err != nil || int64(len(data)) != incoming.Size {
			http.Error(w, "Invalid base64 data or attachment size", http.StatusBadRequest)
			return
		}
		mimeType := "application/octet-stream"
		if incoming.MIMEType != "" {
			parsedType, _, err := mime.ParseMediaType(incoming.MIMEType)
			if err != nil || parsedType == "" {
				http.Error(w, "Invalid attachment MIME type", http.StatusBadRequest)
				return
			}
			mimeType = parsedType
		}
		totalSize += incoming.Size
		contentID := strings.TrimSpace(incoming.ContentID)
		if len(contentID) > 998 || strings.ContainsAny(contentID, "\r\n") {
			http.Error(w, "Invalid attachment content ID", http.StatusBadRequest)
			return
		}
		attachments = append(attachments, email.IncomingAttachment{
			Filename:  filename,
			MIMEType:  mimeType,
			Size:      incoming.Size,
			Data:      data,
			ContentID: contentID,
			Inline:    incoming.Inline && contentID != "",
		})
	}
	if len(payload.HTML) > email.MaxIncomingHTMLBytes {
		http.Error(w, "Email HTML body exceeds the allowed size", http.StatusRequestEntityTooLarge)
		return
	}
	if err := h.emailService.SaveIncomingMessage(email.IncomingMessage{
		Sender:      payload.From,
		Recipient:   payload.To,
		Subject:     payload.Subject,
		Text:        payload.Text,
		HTML:        payload.HTML,
		Attachments: attachments,
	}); err != nil {
		log.Printf("save incoming email: %v", err)
		http.Error(w, "Unable to save incoming email", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func safeAttachmentFilename(filename string) (string, bool) {
	filename = strings.TrimSpace(strings.ReplaceAll(filename, `\`, `/`))
	filename = strings.TrimPrefix(filename, "/")
	if index := strings.LastIndex(filename, "/"); index >= 0 {
		filename = filename[index+1:]
	}
	if filename == "" || len(filename) > 255 || !utf8.ValidString(filename) {
		return "", false
	}
	for _, char := range filename {
		if unicode.IsControl(char) {
			return "", false
		}
	}
	return filename, true
}

func (h *EmailHandler) DownloadAttachment(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodGet) {
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	idText := strings.TrimPrefix(r.URL.Path, "/api/emails/attachments/")
	if idText == "" || strings.Contains(idText, "/") {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	attachment, path, err := h.emailService.AttachmentForMailbox(email.MailboxAddress(user.Username), id)
	if errors.Is(err, email.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("find email attachment %d for user %d: %v", id, user.ID, err)
		http.Error(w, "Unable to load attachment", http.StatusInternalServerError)
		return
	}
	file, err := os.Open(path)
	if err != nil {
		log.Printf("open email attachment %d for user %d: %v", id, user.ID, err)
		http.Error(w, "Unable to load attachment", http.StatusInternalServerError)
		return
	}
	defer file.Close()

	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": attachment.Filename})
	if disposition == "" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Type", attachment.MIMEType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	http.ServeContent(w, r, attachment.Filename, time.Time{}, file)
}

// EmailHTML serves the sanitized HTML body of one email as a standalone
// document for the reader's sandboxed <iframe>. The Content-Security-Policy is
// the second, independent safety layer after sanitizing: it sandboxes the page
// (no scripts, no forms, opaque origin) even if the URL is opened directly, and
// blocks every request except images that the reader chose to load.
func (h *EmailHandler) EmailHTML(w http.ResponseWriter, r *http.Request) {
	// HEAD lets the reader check X-Email-Remote-Images before framing the page.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return
	}
	document, err := h.emailService.MailboxEmailHTML(email.MailboxAddress(user.Username), id)
	if errors.Is(err, email.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		log.Printf("load HTML email %d for user %d: %v", id, user.ID, err)
		http.Error(w, "Unable to load email", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Security-Policy", emailHTMLContentSecurityPolicy(r.URL.Query().Get("images") == "1"))
	// The reader frames this page, so relax the site-wide DENY to same origin.
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if document.HasRemoteImages {
		w.Header().Set("X-Email-Remote-Images", "1")
	}
	_, _ = io.WriteString(w, document.HTML)
}

func emailHTMLContentSecurityPolicy(allowRemoteImages bool) string {
	images := "data:"
	if allowRemoteImages {
		images = "data: https: http:"
	}
	return "sandbox allow-popups allow-popups-to-escape-sandbox; " +
		"default-src 'none'; style-src 'unsafe-inline'; img-src " + images + "; " +
		"font-src data:; script-src 'none'; object-src 'none'; media-src 'none'; " +
		"frame-src 'none'; child-src 'none'; worker-src 'none'; connect-src 'none'; " +
		"form-action 'none'; base-uri 'none'; frame-ancestors 'self'"
}

func (h *EmailHandler) GetEmails(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodGet) {
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	folder := r.URL.Query().Get("folder")
	if folder == "" {
		folder = "inbox"
	}
	emails, err := h.emailService.GetMailboxEmails(email.MailboxAddress(user.Username), folder)
	if err != nil {
		if errors.Is(err, email.ErrInvalidFolder) {
			http.Error(w, "Invalid mailbox folder", http.StatusBadRequest)
			return
		}
		log.Printf("load email mailbox: %v", err)
		http.Error(w, "Unable to load mailbox", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, emails)
}

type SendPayload struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// maxSendUploadBytes covers the attachment limit plus the message text and
// multipart overhead.
const maxSendUploadBytes = email.MaxOutgoingAttachmentsTotalBytes + 2<<20

// SendEmail accepts application/json ({to, subject, body}) or, to send files,
// multipart/form-data with the same fields plus "attachments" file parts.
func (h *EmailHandler) SendEmail(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodPost) {
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var payload SendPayload
	var files []email.OutgoingFile
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		r.Body = http.MaxBytesReader(w, r.Body, maxSendUploadBytes)
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			var maxBytesError *http.MaxBytesError
			if errors.As(err, &maxBytesError) {
				http.Error(w, "Attachments must total 25 MB or less", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "Invalid email payload", http.StatusBadRequest)
			return
		}
		defer r.MultipartForm.RemoveAll()
		payload = SendPayload{To: r.FormValue("to"), Subject: r.FormValue("subject"), Body: r.FormValue("body")}
		headers := r.MultipartForm.File["attachments"]
		if len(headers) > email.MaxOutgoingAttachments {
			http.Error(w, "You can attach up to 10 files", http.StatusRequestEntityTooLarge)
			return
		}
		total := int64(0)
		for _, header := range headers {
			filename, ok := safeAttachmentFilename(header.Filename)
			if !ok {
				http.Error(w, "An attachment has an invalid file name", http.StatusBadRequest)
				return
			}
			if header.Size <= 0 {
				http.Error(w, "Attachments cannot be empty files", http.StatusBadRequest)
				return
			}
			total += header.Size
			if total > email.MaxOutgoingAttachmentsTotalBytes {
				http.Error(w, "Attachments must total 25 MB or less", http.StatusRequestEntityTooLarge)
				return
			}
			file, err := header.Open()
			if err != nil {
				http.Error(w, "Could not read an attachment", http.StatusBadRequest)
				return
			}
			defer file.Close()
			files = append(files, email.OutgoingFile{
				Filename: filename,
				MIMEType: outgoingMIMEType(header.Header.Get("Content-Type")),
				Reader:   file,
			})
		}
	} else if err := decodeJSON(w, r, &payload, 1<<20); err != nil {
		http.Error(w, "Invalid email payload", http.StatusBadRequest)
		return
	}

	payload.To = strings.TrimSpace(payload.To)
	payload.Subject = strings.TrimSpace(payload.Subject)
	if len(payload.To) > 320 || len(payload.Subject) > 998 || len(payload.Body) > 1<<20 {
		http.Error(w, "Email exceeds the allowed size", http.StatusBadRequest)
		return
	}
	to, err := mail.ParseAddress(payload.To)
	if err != nil || to.Address != payload.To || strings.ContainsAny(payload.To, "\r\n") {
		http.Error(w, "A valid recipient address is required", http.StatusBadRequest)
		return
	}
	if payload.Subject == "" || strings.ContainsAny(payload.Subject, "\r\n") ||
		strings.TrimSpace(payload.Body) == "" {
		http.Error(w, "Subject and message body are required", http.StatusBadRequest)
		return
	}
	from := email.MailboxAddress(user.Username)
	if err := h.emailService.SendEmailWithAttachments(from, to.Address, payload.Subject, payload.Body, files); err != nil {
		log.Printf("send email for user %d: %v", user.ID, err)
		var providerError *email.ProviderError
		switch {
		case errors.Is(err, email.ErrAttachmentTooLarge):
			http.Error(w, "Attachments must total 25 MB or less", http.StatusRequestEntityTooLarge)
		case errors.Is(err, email.ErrTooManyAttachments):
			http.Error(w, "You can attach up to 10 files", http.StatusRequestEntityTooLarge)
		case errors.Is(err, email.ErrInvalidAttachment):
			http.Error(w, "Attachments cannot be empty files", http.StatusBadRequest)
		case errors.As(err, &providerError) && providerError.Status == http.StatusUnprocessableEntity:
			http.Error(w, "The email provider rejected this message or one of its attachments.", http.StatusBadGateway)
		default:
			http.Error(w, "Unable to send email. Please try again later.", http.StatusBadGateway)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// outgoingMIMEType keeps the browser-reported type when it is well formed.
func outgoingMIMEType(value string) string {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil || mediaType == "" || !strings.Contains(mediaType, "/") {
		return "application/octet-stream"
	}
	return mediaType
}

type emailActionPayload struct {
	ID   int64 `json:"id"`
	Read *bool `json:"read,omitempty"`
}

func (h *EmailHandler) MarkRead(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodPost) {
		return
	}
	user, payload, ok := h.actionPayload(w, r)
	if !ok {
		return
	}
	if payload.Read == nil {
		http.Error(w, "Read state is required", http.StatusBadRequest)
		return
	}
	if err := h.emailService.MarkRead(email.MailboxAddress(user.Username), payload.ID, *payload.Read); err != nil {
		h.writeActionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *EmailHandler) MoveToTrash(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodPost) {
		return
	}
	user, payload, ok := h.actionPayload(w, r)
	if !ok {
		return
	}
	if err := h.emailService.MoveToTrash(email.MailboxAddress(user.Username), payload.ID); err != nil {
		h.writeActionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *EmailHandler) Restore(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodPost) {
		return
	}
	user, payload, ok := h.actionPayload(w, r)
	if !ok {
		return
	}
	if err := h.emailService.Restore(email.MailboxAddress(user.Username), payload.ID); err != nil {
		h.writeActionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *EmailHandler) DeleteFromTrash(w http.ResponseWriter, r *http.Request) {
	if !requireEmailMethod(w, r, http.MethodPost) {
		return
	}
	user, payload, ok := h.actionPayload(w, r)
	if !ok {
		return
	}
	if err := h.emailService.DeleteFromTrash(email.MailboxAddress(user.Username), payload.ID); err != nil {
		h.writeActionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *EmailHandler) actionPayload(w http.ResponseWriter, r *http.Request) (auth.User, emailActionPayload, bool) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return auth.User{}, emailActionPayload{}, false
	}
	var payload emailActionPayload
	if err := decodeJSON(w, r, &payload, 4<<10); err != nil || payload.ID < 1 {
		http.Error(w, "A valid email ID is required", http.StatusBadRequest)
		return auth.User{}, emailActionPayload{}, false
	}
	return user, payload, true
}

func (h *EmailHandler) writeActionError(w http.ResponseWriter, err error) {
	if errors.Is(err, email.ErrNotFound) {
		http.Error(w, "Email not found in this mailbox", http.StatusNotFound)
		return
	}
	log.Printf("update email mailbox: %v", err)
	http.Error(w, "Unable to update email", http.StatusInternalServerError)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, target any, maxBytes int64) error {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return errors.New("content type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return decodeJSONPayload(body, target, true)
}

func decodeJSONPayload(body []byte, target any, disallowUnknownFields bool) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if disallowUnknownFields {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request must contain one JSON value")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("write email API response: %v", err)
	}
}

func requireEmailMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	return false
}
