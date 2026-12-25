package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omarmaarouf18/weft/kit/auth/jwt"
	"github.com/omarmaarouf18/weft/kit/httpx"
	"github.com/omarmaarouf18/weft/kit/storage"
)

const maxAttachment = 10 << 20

// allowedTypes are the sniffed content types an attachment may have.
var allowedTypes = map[string]bool{"image/jpeg": true, "image/png": true, "application/pdf": true}

// Attachments serves ticket attachment upload and view.
type Attachments struct {
	chat    *Chat
	files   storage.Storage // nil: storage unusable, routes answer 503
	signer  *urlSigner
	baseURL string // public prefix of the view route, e.g. /api/v1
	ttl     time.Duration
}

func storageUnavailable(w http.ResponseWriter, r *http.Request) {
	httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, "attachment_storage_unavailable", "attachment storage unavailable", nil)
}

// Upload serves POST /chat/tickets/{id}/attachment (multipart "file", optional "content").
func (a *Attachments) Upload(w http.ResponseWriter, r *http.Request) {
	if a.files == nil {
		storageUnavailable(w, r)
		return
	}
	caller, err := a.chat.identity.Resolve(r.Context(), clientIP(r), tokenFrom(r))
	if err != nil {
		if errors.Is(err, errUnavailable) {
			authFailure(w, r, err)
			return
		}
		httpx.WriteSafeError(w, r, http.StatusUnauthorized, httpx.ErrCodeUnauthorized, "unauthorized", nil)
		return
	}
	ticketID := r.PathValue("id")
	if ticketID == "" {
		ticketID = r.URL.Query().Get("ticket_id")
	}
	if ticketID == "" {
		writeErr(w, http.StatusBadRequest, "ticket_id is required")
		return
	}
	ok, err := a.chat.access.Can(r.Context(), caller.ID, "ticket:"+ticketID)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service temporarily unavailable", err)
		return
	}
	if !ok {
		// Missing and foreign tickets look the same.
		writeErr(w, http.StatusNotFound, "ticket not found")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAttachment+64<<10)
	file, header, err := r.FormFile("file")
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, "file exceeds maximum allowed size of 10MB")
			return
		}
		writeErr(w, http.StatusBadRequest, "file is required")
		return
	}
	defer file.Close()
	if header.Size <= 0 {
		writeErr(w, http.StatusBadRequest, "file cannot be empty")
		return
	}
	if header.Size > maxAttachment {
		writeErr(w, http.StatusRequestEntityTooLarge, "file exceeds maximum allowed size of 10MB")
		return
	}

	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	ctype, _, _ := strings.Cut(http.DetectContentType(head), ";")
	if bytes.HasPrefix(head, []byte("%PDF-")) {
		ctype = "application/pdf"
	}
	if !allowedTypes[ctype] {
		writeErr(w, http.StatusBadRequest, "unsupported file type: only JPEG, PNG, and PDF files are allowed")
		return
	}

	key, err := jwt.NewUUID()
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to store attachment", err)
		return
	}
	if err := a.files.Upload(r.Context(), key, io.MultiReader(bytes.NewReader(head), file), ctype); err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to store attachment", err)
		return
	}
	name := cleanName(header.Filename)
	token, err := a.signer.sign(viewClaims{Key: key, Ticket: ticketID, User: caller.ID, Name: name, Type: ctype, Exp: time.Now().Add(a.ttl).Unix()})
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to generate signed URL", err)
		return
	}
	content := strings.TrimSpace(r.FormValue("content"))
	if content == "" {
		content = name
	}
	now := time.Now().UTC()
	m := &Message{
		Channel: "ticket:" + ticketID, SenderID: caller.ID, SenderUsername: a.chat.displayName(r.Context(), caller, "ticket:"+ticketID),
		Content: content, Type: "attachment", AttachmentKey: key,
		AttachmentURL:  a.baseURL + "/chat/attachments/view?token=" + url.QueryEscape(token),
		AttachmentName: name, AttachmentType: ctype, AttachmentSize: header.Size, CreatedAt: &now,
	}
	if err := a.chat.store.SaveMessage(r.Context(), m); err != nil {
		_ = a.files.Delete(r.Context(), key)
		httpx.WriteSafeError(w, r, http.StatusInternalServerError, httpx.ErrCodeInternal, "failed to persist message", err)
		return
	}
	a.chat.publish(r.Context(), m)
	a.chat.audit.Emit(r.Context(), "TICKET_ATTACHMENT_UPLOADED", caller.ID, "", fmt.Sprintf("ticket=%s size=%d type=%s", ticketID, header.Size, ctype), httpx.GetIP(r))
	writeJSON(w, http.StatusOK, m)
}

// View serves GET /chat/attachments/view?token=. The signed token proves the
// link was issued; access is re-checked for the presenter (or, for a plain
// link without credentials, for the user it was issued to) so a removed
// participant loses access before the link expires.
func (a *Attachments) View(w http.ResponseWriter, r *http.Request) {
	if a.files == nil {
		storageUnavailable(w, r)
		return
	}
	tok := r.URL.Query().Get("token")
	if tok == "" {
		writeErr(w, http.StatusUnauthorized, "missing token query parameter")
		return
	}
	claims, err := a.signer.verify(tok)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusForbidden, httpx.ErrCodeInvalidToken, "invalid or expired attachment token", nil)
		return
	}
	who := claims.User
	if cred := credentialOnly(r); cred != "" {
		if c, err := a.chat.identity.Resolve(r.Context(), clientIP(r), cred); err == nil {
			who = c.ID
		}
	}
	ok, err := a.chat.access.Can(r.Context(), who, "ticket:"+claims.Ticket)
	if err != nil {
		httpx.WriteSafeError(w, r, http.StatusServiceUnavailable, httpx.ErrCodeUnavailable, "service temporarily unavailable", err)
		return
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "not authorized to view attachments for this ticket")
		return
	}
	f, err := a.files.OpenFile(claims.Key)
	if err != nil {
		writeErr(w, http.StatusNotFound, "attachment not found or failed to decrypt")
		return
	}
	defer f.Close()
	if size, err := a.files.Size(claims.Key); err == nil {
		w.Header().Set("Content-Length", fmt.Sprint(size))
	}
	w.Header().Set("Content-Type", claims.Type)
	disp := mime.FormatMediaType("inline", map[string]string{"filename": claims.Name})
	if disp == "" {
		disp = `inline; filename="attachment"`
	}
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Cache-Control", "private, no-store")
	a.chat.audit.Emit(r.Context(), "TICKET_ATTACHMENT_VIEWED", who, "", "ticket="+claims.Ticket, httpx.GetIP(r))
	_, _ = io.Copy(w, f)
}

// credentialOnly is tokenFrom without the query parameter, which on this
// route holds the signed link, not a credential.
func credentialOnly(r *http.Request) string {
	q := r.URL.Query()
	q.Del("token")
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = q.Encode()
	return tokenFrom(r2)
}

// cleanName keeps a display name: base name only, no control characters,
// at most 200 characters.
func cleanName(n string) string {
	n = filepath.Base(strings.ReplaceAll(n, "\\", "/"))
	n = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, n)
	if n == "" || n == "." || n == "/" {
		return "attachment"
	}
	for utf8.RuneCountInString(n) > 200 {
		_, size := utf8.DecodeLastRuneInString(n)
		n = n[:len(n)-size]
	}
	return n
}

// viewClaims is what a signed attachment link carries.
type viewClaims struct {
	Key    string `json:"k"`
	Ticket string `json:"t"`
	User   string `json:"u"`
	Name   string `json:"n"`
	Type   string `json:"c"`
	Exp    int64  `json:"e"`
}

// urlSigner issues and checks HMAC-SHA256 signed attachment links.
type urlSigner struct{ key []byte }

func newURLSigner(secret string) *urlSigner {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("saas-chat/attachment-links"))
	return &urlSigner{key: m.Sum(nil)}
}

func (s *urlSigner) mac(payload string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (s *urlSigner) sign(c viewClaims) (string, error) {
	b, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + s.mac(p), nil
}

var errBadLink = errors.New("invalid attachment link")

func (s *urlSigner) verify(tok string) (viewClaims, error) {
	var c viewClaims
	p, sig, ok := strings.Cut(tok, ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(s.mac(p))) {
		return c, errBadLink
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Key == "" || c.Ticket == "" {
		return c, errBadLink
	}
	if time.Now().Unix() > c.Exp {
		return c, errBadLink
	}
	if !allowedTypes[c.Type] {
		c.Type = "application/octet-stream"
	}
	return c, nil
}
