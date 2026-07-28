package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
	_ "modernc.org/sqlite"
)

//go:embed web/*
var webFS embed.FS

// staticFS is the subtree published at /static/. Serving webFS itself would
// also expose web/index.html, the unrendered template, so assets live in
// web/static and nothing outside it is reachable.
var staticFS = mustSub(webFS, "web/static")

func mustSub(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

var codePattern = regexp.MustCompile(`^[a-z0-9-]+$`)

type config struct {
	Address string
	DBPath  string
	// SecureCookies is "auto", "always" or "never". "auto" marks the session
	// cookie Secure when the request arrived over TLS, directly or according
	// to X-Forwarded-Proto; behind a proxy that does not set that header, set
	// it to "always".
	SecureCookies string
	Password      string
}

type paste struct {
	Code        string       `json:"code"`
	Content     string       `json:"content"`
	HTML        string       `json:"html"`
	Public      bool         `json:"public"`
	UpdatedAt   time.Time    `json:"updated_at"`
	Attachments []attachment `json:"attachments"`
}

type attachment struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Image       bool   `json:"image"`
}

type pasteSummary struct {
	Code      string     `json:"code"`
	Public    bool       `json:"public"`
	UpdatedAt *time.Time `json:"updated_at"`
}

const pastesPerPage = 20

type server struct {
	db            *sql.DB
	config        config
	index         *template.Template
	markdown      goldmark.Markdown
	logins        *loginLimiter
	attachmentDir string
	attachmentMu  sync.Mutex
	// Upload limits, overridden in tests to keep the fixtures small.
	maxAttachmentBytes int64
	maxUploadBytes     int64
}

const (
	// A single global password is the whole authorisation model, so failed
	// logins are capped to make online guessing impractical. The per-client
	// cap is the one that matters day to day; the global cap is the backstop
	// for an attacker spreading attempts across addresses, and is loose
	// enough that it cannot be used to lock out a legitimate user for long.
	maxLoginFailures       = 10
	maxGlobalLoginFailures = 100
	loginFailureWindow     = 15 * time.Minute
)

// loginLimiter counts recent failed logins per client address and in total.
// It is deliberately in-memory: restarts clear it, which is acceptable for a
// single-process service and keeps the deployment free of extra state.
type loginLimiter struct {
	mutex   sync.Mutex
	clients map[string]*loginFailures
	global  loginFailures
}

type loginFailures struct {
	count int
	until time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{clients: make(map[string]*loginFailures)}
}

// allow reports whether client may attempt a login now, and how long it must
// wait if not.
func (l *loginLimiter) allow(client string, now time.Time) (bool, time.Duration) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.prune(now)
	if l.global.count >= maxGlobalLoginFailures && now.Before(l.global.until) {
		return false, l.global.until.Sub(now)
	}
	if record, ok := l.clients[client]; ok && record.count >= maxLoginFailures && now.Before(record.until) {
		return false, record.until.Sub(now)
	}
	return true, 0
}

func (l *loginLimiter) recordFailure(client string, now time.Time) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.prune(now)
	record, ok := l.clients[client]
	if !ok {
		record = &loginFailures{}
		l.clients[client] = record
	}
	record.count++
	record.until = now.Add(loginFailureWindow)
	l.global.count++
	l.global.until = now.Add(loginFailureWindow)
}

func (l *loginLimiter) recordSuccess(client string) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	delete(l.clients, client)
}

// prune drops expired records; callers must hold the mutex. Doing this on
// every call keeps the map from growing without a background goroutine.
func (l *loginLimiter) prune(now time.Time) {
	for client, record := range l.clients {
		if !now.Before(record.until) {
			delete(l.clients, client)
		}
	}
	if !now.Before(l.global.until) {
		l.global = loginFailures{}
	}
}

func main() {
	configPath := "data/config.toml"
	if len(os.Args) == 3 && os.Args[1] == "-config" {
		configPath = os.Args[2]
	} else if len(os.Args) != 1 {
		log.Fatalf("usage: %s [-config path]", filepath.Base(os.Args[0]))
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		log.Fatal(err)
	}
	for _, warning := range passwordWarnings(cfg) {
		log.Printf("WARNING: %s", warning)
	}
	db, err := sql.Open("sqlite", databaseDSN(cfg.DBPath))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := initDB(db); err != nil {
		log.Fatal(err)
	}

	index, err := template.ParseFS(webFS, "web/index.html")
	if err != nil {
		log.Fatal(err)
	}
	app := &server{
		db:            db,
		config:        cfg,
		index:         index,
		logins:        newLoginLimiter(),
		markdown:      newMarkdown(),
		attachmentDir: filepath.Join(filepath.Dir(cfg.DBPath), "attachments"),

		maxAttachmentBytes: defaultMaxAttachmentBytes,
		maxUploadBytes:     defaultMaxUploadBytes,
	}
	if err := os.MkdirAll(app.attachmentDir, 0o700); err != nil {
		log.Fatal(err)
	}

	httpServer := &http.Server{
		Addr:              cfg.Address,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Printf("paste listening on http://%s", cfg.Address)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
}

// defaultPassword is the password in the committed data/config.toml. It is
// public, so any deployment still using it is effectively unauthenticated.
const defaultPassword = "qwe123"

const minPasswordLength = 12

// passwordWarnings describes anything alarming about the configured password.
// These are warnings rather than errors so an existing deployment is never
// locked out by an upgrade, but they are logged at startup where an operator
// who has forgotten to edit the config will see them.
func passwordWarnings(cfg config) []string {
	var warnings []string
	if cfg.Password == defaultPassword {
		warnings = append(warnings,
			"auth.password is still the default from the repository, which is public: change it now")
	}
	if len(cfg.Password) < minPasswordLength {
		warnings = append(warnings,
			fmt.Sprintf("auth.password is shorter than %d characters and is exposed to guessing", minPasswordLength))
	}
	// Only worth saying when the password is already weak: Docker deployments
	// legitimately bind 0.0.0.0 and should not be nagged on every start.
	if len(warnings) > 0 && !strings.HasPrefix(cfg.Address, "127.0.0.1:") && !strings.HasPrefix(cfg.Address, "localhost:") {
		warnings = append(warnings,
			fmt.Sprintf("server.address %s accepts connections from other hosts", cfg.Address))
	}
	return warnings
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	// {$} anchors the pattern to the root exactly; a bare "GET /" is a prefix
	// match that would render the index for every unmatched path.
	mux.HandleFunc("GET /{$}", s.indexPage)
	mux.HandleFunc("GET /p/{code}", s.indexPage)
	mux.HandleFunc("GET /browse", s.indexPage)
	mux.HandleFunc("POST /api/login", s.login)
	mux.HandleFunc("POST /api/logout", s.logout)
	mux.HandleFunc("GET /api/pastes", s.listPastes)
	mux.HandleFunc("GET /api/pastes/latest", s.latestPaste)
	mux.HandleFunc("GET /api/pastes/{code}", s.getPaste)
	mux.HandleFunc("PUT /api/pastes/{code}", s.savePaste)
	mux.HandleFunc("DELETE /api/pastes/{code}", s.deletePaste)
	mux.HandleFunc("POST /api/pastes/{code}/attachments", s.uploadAttachments)
	mux.HandleFunc("GET /api/pastes/{code}/attachments/{id}", s.downloadAttachment)
	mux.HandleFunc("DELETE /api/pastes/{code}/attachments/{id}", s.deleteAttachment)
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticHandler()))
	// Browsers ask for /favicon.ico directly when no <link rel="icon"> applies.
	mux.Handle("GET /favicon.ico", http.RedirectHandler("/static/favicon.ico", http.StatusMovedPermanently))
	return securityHeaders(mux)
}

// staticHandler serves the embedded assets, answering 404 for anything that is
// not a regular file in staticFS. Going through fs.Stat first avoids the file
// server's directory listings and its /index.html redirects, both of which
// would answer something other than 404 for paths that do not exist.
func staticHandler() http.Handler {
	files := http.FileServerFS(staticFS)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, err := fs.Stat(staticFS, strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})
}

func (s *server) indexPage(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if code != "" && !validCode(code) {
		http.NotFound(w, r)
		return
	}
	data := struct {
		Authenticated bool
		InitialCode   string
		InitialBrowse bool
	}{s.authenticated(r), code, r.URL.Path == "/browse"}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.index.Execute(w, data); err != nil {
		log.Printf("render index: %v", err)
	}
}

func (s *server) login(w http.ResponseWriter, r *http.Request) {
	client := clientAddress(r)
	now := time.Now()
	if allowed, retryAfter := s.logins.allow(client, now); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(int(retryAfter.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "too many failed logins, try again later")
		return
	}
	var body struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	if subtle.ConstantTimeCompare([]byte(body.Password), []byte(s.config.Password)) != 1 {
		s.logins.recordFailure(client, now)
		log.Printf("failed login from %s", client)
		writeError(w, http.StatusUnauthorized, "incorrect password")
		return
	}
	s.logins.recordSuccess(client)
	expires := now.Add(7 * 24 * time.Hour)
	http.SetCookie(w, &http.Cookie{
		Name:     "paste_session",
		Value:    s.sessionValue(expires),
		Path:     "/",
		HttpOnly: true,
		Secure:   s.secureCookie(r),
		SameSite: http.SameSiteStrictMode,
		Expires:  expires,
		MaxAge:   7 * 24 * 60 * 60,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *server) logout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: "paste_session", Value: "", Path: "/", HttpOnly: true,
		Secure: s.secureCookie(r), SameSite: http.SameSiteStrictMode, MaxAge: -1,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

// secureCookie reports whether the session cookie should carry the Secure
// attribute, keeping a week-long credential off any plaintext request to the
// same host. Trusting X-Forwarded-Proto here is safe because a forged header
// can only make the cookie stricter, never weaker.
func (s *server) secureCookie(r *http.Request) bool {
	switch s.config.SecureCookies {
	case "always":
		return true
	case "never":
		return false
	default:
		return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	}
}

func (s *server) latestPaste(w http.ResponseWriter, r *http.Request) {
	query := `SELECT code, content, public, updated_at FROM pastes`
	if !s.authenticated(r) {
		query += ` WHERE public = 1`
	}
	query += ` ORDER BY updated_at DESC LIMIT 1`
	s.queryPaste(w, query)
}

func (s *server) listPastes(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		writeError(w, http.StatusUnauthorized, "login required")
		return
	}
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		var err error
		page, err = strconv.Atoi(raw)
		if err != nil || page < 1 {
			writeError(w, http.StatusBadRequest, "page must be a positive integer")
			return
		}
	}

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pastes`).Scan(&total); err != nil {
		log.Printf("count pastes: %v", err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	totalPages := (total + pastesPerPage - 1) / pastesPerPage
	if totalPages == 0 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}

	rows, err := s.db.Query(`
		SELECT code, public, updated_at
		FROM pastes
		ORDER BY updated_at DESC, code ASC
		LIMIT ? OFFSET ?
	`, pastesPerPage, (page-1)*pastesPerPage)
	if err != nil {
		log.Printf("list pastes: %v", err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer rows.Close()

	items := make([]pasteSummary, 0, pastesPerPage)
	for rows.Next() {
		var item pasteSummary
		var public int
		var updated string
		if err := rows.Scan(&item.Code, &public, &updated); err != nil {
			log.Printf("scan paste list: %v", err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		item.Public = public == 1
		if parsed, err := time.Parse(time.RFC3339Nano, updated); err != nil {
			log.Printf("paste %s: unparsable updated_at %q: %v", item.Code, updated, err)
		} else {
			item.UpdatedAt = &parsed
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		log.Printf("iterate paste list: %v", err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pastes":      items,
		"page":        page,
		"total_pages": totalPages,
		"total":       total,
	})
}

func (s *server) getPaste(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	if !validCode(code) {
		writeError(w, http.StatusBadRequest, "invalid paste code")
		return
	}
	query := `SELECT code, content, public, updated_at FROM pastes WHERE code = ?`
	if !s.authenticated(r) {
		query += ` AND public = 1`
	}
	s.queryPaste(w, query, code)
}

func (s *server) queryPaste(w http.ResponseWriter, query string, args ...any) {
	var p paste
	var public int
	var updated string
	err := s.db.QueryRow(query, args...).Scan(&p.Code, &p.Content, &public, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "paste not found")
		return
	}
	if err != nil {
		log.Printf("query paste: %v", err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	p.Public = public == 1
	// A row written by hand or by another version can hold a timestamp this
	// does not understand. Reporting the zero time is still the most useful
	// answer, but the cause should not vanish silently.
	p.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		log.Printf("paste %s: unparsable updated_at %q: %v", p.Code, updated, err)
	}
	p.HTML = s.renderMarkdown(p.Content)
	p.Attachments, err = s.attachments(p.Code)
	if err != nil {
		log.Printf("list attachments for paste %s: %v", p.Code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *server) savePaste(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		writeError(w, http.StatusUnauthorized, "login required")
		return
	}
	code := r.PathValue("code")
	if !validCode(code) {
		writeError(w, http.StatusBadRequest, "codes may contain only lowercase letters, numbers, and hyphens")
		return
	}
	var body struct {
		Content string `json:"content"`
		Public  bool   `json:"public"`
	}
	if err := decodeJSON(w, r, &body); err != nil {
		writeDecodeError(w, err)
		return
	}
	if len(body.Content) > maxContentBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "paste is too large")
		return
	}
	now := time.Now().UTC()
	_, err := s.db.Exec(`
		INSERT INTO pastes (code, content, public, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(code) DO UPDATE SET
			content = excluded.content,
			public = excluded.public,
			updated_at = excluded.updated_at
	`, code, body.Content, body.Public, now.Format(time.RFC3339Nano))
	if err != nil {
		log.Printf("save paste: %v", err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	items, err := s.attachments(code)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	writeJSON(w, http.StatusOK, paste{
		Code: code, Content: body.Content, HTML: s.renderMarkdown(body.Content),
		Public: body.Public, UpdatedAt: now, Attachments: items,
	})
}

func (s *server) deletePaste(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		writeError(w, http.StatusUnauthorized, "login required")
		return
	}
	code := r.PathValue("code")
	if !validCode(code) {
		writeError(w, http.StatusBadRequest, "invalid paste code")
		return
	}
	s.attachmentMu.Lock()
	defer s.attachmentMu.Unlock()
	rows, err := s.db.Query(`SELECT stored_name FROM attachments WHERE paste_code = ?`, code)
	if err != nil {
		log.Printf("delete paste %s: list attachments: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	var files []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		files = append(files, name)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := rows.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	// The rows go first and the files only after the commit succeeds. A file
	// left behind by a failed unlink is invisible dead weight, whereas a row
	// left behind by a failed commit points the UI at a download that can no
	// longer be served.
	tx, err := s.db.Begin()
	if err != nil {
		log.Printf("delete paste %s: begin: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM attachments WHERE paste_code = ?`, code); err != nil {
		log.Printf("delete paste %s: delete attachments: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	result, err := tx.Exec(`DELETE FROM pastes WHERE code = ?`, code)
	if err != nil {
		log.Printf("delete paste %s: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	affected, err := result.RowsAffected()
	if err != nil {
		log.Printf("delete paste %s: rows affected: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	// Answering 404 for a code that was not there keeps the caller honest about
	// what it actually removed; the UI relies on it to report a stale entry
	// rather than claiming a successful delete.
	if affected == 0 {
		writeError(w, http.StatusNotFound, "paste not found")
		return
	}
	if err := tx.Commit(); err != nil {
		log.Printf("delete paste %s: commit: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	for _, name := range files {
		if err := os.Remove(filepath.Join(s.attachmentDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("delete paste %s: orphaned attachment file %s: %v", code, name, err)
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": code})
}

// Defaults for the server's per-file and per-request upload limits.
const defaultMaxAttachmentBytes = 50 * 1024 * 1024
const defaultMaxUploadBytes = 200 * 1024 * 1024

func (s *server) attachments(code string) ([]attachment, error) {
	rows, err := s.db.Query(`
		SELECT id, original_name, content_type, size, is_image
		FROM attachments WHERE paste_code = ? ORDER BY created_at, id`, code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]attachment, 0)
	for rows.Next() {
		var item attachment
		var image int
		if err := rows.Scan(&item.ID, &item.Name, &item.ContentType, &item.Size, &image); err != nil {
			return nil, err
		}
		item.Image = image == 1
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *server) uploadAttachments(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		writeError(w, http.StatusUnauthorized, "login required")
		return
	}
	code := r.PathValue("code")
	if !validCode(code) {
		writeError(w, http.StatusBadRequest, "invalid paste code")
		return
	}
	// Checked before reading the body so an upload against a missing code fails
	// immediately instead of after streaming megabytes. The authoritative check
	// happens again under the lock once the files are on disk.
	if ok, err := s.pasteExists(code); err != nil {
		log.Printf("upload attachments for %s: %v", code, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	} else if !ok {
		writeError(w, http.StatusNotFound, "paste not found")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.maxUploadBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected a multipart upload")
		return
	}
	// Files are streamed to disk without the lock: the parts arrive at the
	// client's pace, and holding a global mutex for that long would stall every
	// other upload and paste deletion. Nothing is visible until the metadata is
	// committed below, so a half-finished upload only leaves files to unlink.
	stored := make([]storedAttachment, 0)
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			rollbackUploads(s.attachmentDir, stored)
			s.writeUploadError(w, err)
			return
		}
		if part.FormName() != "files" || part.FileName() == "" {
			part.Close()
			continue
		}
		item, err := s.storeAttachment(part)
		part.Close()
		if err != nil {
			rollbackUploads(s.attachmentDir, stored)
			s.writeUploadError(w, err)
			return
		}
		stored = append(stored, item)
	}
	if len(stored) == 0 {
		writeError(w, http.StatusBadRequest, "no files supplied")
		return
	}

	s.attachmentMu.Lock()
	defer s.attachmentMu.Unlock()
	// The paste may have been deleted while the body was streaming in, which
	// would leave rows referencing a code that no longer exists.
	if ok, err := s.pasteExists(code); err != nil || !ok {
		rollbackUploads(s.attachmentDir, stored)
		if err != nil {
			log.Printf("upload attachments for %s: %v", code, err)
			writeError(w, http.StatusInternalServerError, "database error")
			return
		}
		writeError(w, http.StatusNotFound, "paste not found")
		return
	}
	if err := s.recordAttachments(code, stored); err != nil {
		rollbackUploads(s.attachmentDir, stored)
		log.Printf("record attachments for %s: %v", code, err)
		writeError(w, http.StatusInternalServerError, "could not store attachment")
		return
	}
	uploaded := make([]attachment, 0, len(stored))
	for _, item := range stored {
		uploaded = append(uploaded, item.attachment)
	}
	writeJSON(w, http.StatusCreated, uploaded)
}

func (s *server) pasteExists(code string) (bool, error) {
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM pastes WHERE code = ?`, code).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// recordAttachments makes an upload visible, all rows or none.
func (s *server) recordAttachments(code string, items []storedAttachment) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, item := range items {
		if _, err := tx.Exec(`
			INSERT INTO attachments
				(id, paste_code, original_name, stored_name, content_type, size, is_image, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			item.ID, code, item.Name, item.ID, item.ContentType, item.Size, item.Image,
			item.createdAt.Format(time.RFC3339Nano)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// errAttachmentTooLarge marks a single file over maxAttachmentBytes, as opposed
// to the whole request exceeding maxUploadBytes, which surfaces as a
// *http.MaxBytesError. The two limits get different messages because they need
// different fixes from the user.
var errAttachmentTooLarge = errors.New("attachment too large")

func (s *server) writeUploadError(w http.ResponseWriter, err error) {
	if errors.Is(err, errAttachmentTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("an attachment is larger than the %d MiB per-file limit", s.maxAttachmentBytes/1024/1024))
		return
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("the upload is larger than the %d MiB total limit", s.maxUploadBytes/1024/1024))
		return
	}
	log.Printf("store attachment: %v", err)
	writeError(w, http.StatusInternalServerError, "could not store attachment")
}

// storedAttachment is an upload that is on disk but not yet in the database.
type storedAttachment struct {
	attachment
	createdAt time.Time
}

func (s *server) storeAttachment(part *multipart.Part) (storedAttachment, error) {
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return storedAttachment{}, err
	}
	id := fmt.Sprintf("%x", random)
	path := filepath.Join(s.attachmentDir, id)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return storedAttachment{}, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = file.Close()
			_ = os.Remove(path)
		}
	}()
	head := make([]byte, 512)
	n, readErr := io.ReadFull(part, head)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return storedAttachment{}, readErr
	}
	head = head[:n]
	contentType := http.DetectContentType(head)
	if _, err := file.Write(head); err != nil {
		return storedAttachment{}, err
	}
	written, err := io.Copy(file, io.LimitReader(part, s.maxAttachmentBytes-int64(n)+1))
	if err != nil {
		return storedAttachment{}, err
	}
	size := int64(n) + written
	if size > s.maxAttachmentBytes {
		return storedAttachment{}, errAttachmentTooLarge
	}
	if err := file.Close(); err != nil {
		return storedAttachment{}, err
	}
	name := filepath.Base(strings.ReplaceAll(part.FileName(), "\\", "/"))
	if name == "." || name == "" {
		name = "attachment"
	}
	keep = true
	return storedAttachment{
		attachment: attachment{
			ID: id, Name: name, ContentType: contentType, Size: size, Image: safeImageType(contentType),
		},
		createdAt: time.Now().UTC(),
	}, nil
}

func safeImageType(contentType string) bool {
	switch contentType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

// rollbackUploads discards files from an upload that never became visible. The
// metadata is only written once every part has landed, so there are no rows to
// undo here.
func rollbackUploads(dir string, items []storedAttachment) {
	for _, item := range items {
		if err := os.Remove(filepath.Join(dir, item.ID)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("roll back upload %s: %v", item.ID, err)
		}
	}
}

func (s *server) attachmentRecord(w http.ResponseWriter, r *http.Request) (attachment, string, bool) {
	code, id := r.PathValue("code"), r.PathValue("id")
	if !validCode(code) || len(id) != 32 {
		writeError(w, http.StatusBadRequest, "invalid attachment")
		return attachment{}, "", false
	}
	query := `SELECT a.original_name, a.stored_name, a.content_type, a.size, a.is_image
		FROM attachments a JOIN pastes p ON p.code = a.paste_code
		WHERE a.id = ? AND a.paste_code = ?`
	if !s.authenticated(r) {
		query += ` AND p.public = 1`
	}
	var item attachment
	var stored string
	var image int
	err := s.db.QueryRow(query, id, code).Scan(&item.Name, &stored, &item.ContentType, &item.Size, &image)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "attachment not found")
		return attachment{}, "", false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "database error")
		return attachment{}, "", false
	}
	item.ID, item.Image = id, image == 1
	return item, stored, true
}

func (s *server) downloadAttachment(w http.ResponseWriter, r *http.Request) {
	item, stored, ok := s.attachmentRecord(w, r)
	if !ok {
		return
	}
	disposition := "attachment"
	if item.Image {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", item.ContentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": item.Name}))
	http.ServeFile(w, r, filepath.Join(s.attachmentDir, stored))
}

func (s *server) deleteAttachment(w http.ResponseWriter, r *http.Request) {
	if !s.authenticated(r) {
		writeError(w, http.StatusUnauthorized, "login required")
		return
	}
	s.attachmentMu.Lock()
	defer s.attachmentMu.Unlock()
	item, stored, ok := s.attachmentRecord(w, r)
	if !ok {
		return
	}
	// Same ordering as deletePaste: drop the row first, so a failed unlink
	// leaves an unreferenced file rather than a row with no file behind it.
	if _, err := s.db.Exec(`DELETE FROM attachments WHERE id = ?`, item.ID); err != nil {
		log.Printf("delete attachment %s: %v", item.ID, err)
		writeError(w, http.StatusInternalServerError, "database error")
		return
	}
	if err := os.Remove(filepath.Join(s.attachmentDir, stored)); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("delete attachment %s: orphaned file %s: %v", item.ID, stored, err)
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": item.ID})
}

func (s *server) renderMarkdown(source string) string {
	var out bytes.Buffer
	if err := s.markdown.Convert([]byte(source), &out); err != nil {
		return template.HTMLEscapeString(source)
	}
	return out.String()
}

func newMarkdown() goldmark.Markdown {
	return goldmark.New(
		goldmark.WithExtensions(extension.GFM, extension.Linkify),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
			parser.WithASTTransformers(util.Prioritized(externalLinks{}, 100)),
		),
	)
}

// externalLinks marks every rendered link to open in a new tab. Setting the
// attributes on the AST leaves the escaping to goldmark; the previous
// string rewrite of the rendered HTML depended on the exact output format and
// would have started injecting attributes into unintended places had the
// renderer or its options ever changed.
type externalLinks struct{}

func (externalLinks) Transform(doc *ast.Document, _ text.Reader, _ parser.Context) {
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch node.Kind() {
		case ast.KindLink, ast.KindAutoLink:
			node.SetAttributeString("target", []byte("_blank"))
			node.SetAttributeString("rel", []byte("noopener noreferrer"))
		}
		return ast.WalkContinue, nil
	})
}

func (s *server) authenticated(r *http.Request) bool {
	cookie, err := r.Cookie("paste_session")
	if err != nil {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return false
	}
	parts := strings.Split(string(raw), ".")
	if len(parts) != 2 {
		return false
	}
	expires, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > expires {
		return false
	}
	expected := s.sign(parts[0])
	return hmac.Equal([]byte(parts[1]), []byte(expected))
}

func (s *server) sessionValue(expires time.Time) string {
	timestamp := strconv.FormatInt(expires.Unix(), 10)
	return base64.RawURLEncoding.EncodeToString([]byte(timestamp + "." + s.sign(timestamp)))
}

func (s *server) sign(value string) string {
	mac := hmac.New(sha256.New, []byte(s.config.Password))
	_, _ = mac.Write([]byte("paste-session:" + value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func loadConfig(path string) (config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, fmt.Errorf("read config: %w", err)
	}
	cfg := config{Address: "127.0.0.1:3948", DBPath: "paste.db", SecureCookies: "auto"}
	section := ""
	for lineNumber, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(stripComment(raw))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			return config{}, fmt.Errorf("config line %d: expected key = value", lineNumber+1)
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(parts[1])
		if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
			return config{}, fmt.Errorf("config line %d: values must be quoted", lineNumber+1)
		}
		value, err = strconv.Unquote(value)
		if err != nil {
			return config{}, fmt.Errorf("config line %d: %w", lineNumber+1, err)
		}
		switch section + "." + key {
		case "server.address":
			cfg.Address = value
		case "server.secure_cookies":
			switch value {
			case "auto", "always", "never":
				cfg.SecureCookies = value
			default:
				return config{}, fmt.Errorf("config line %d: secure_cookies must be auto, always or never", lineNumber+1)
			}
		case "database.path":
			cfg.DBPath = value
		case "auth.password":
			cfg.Password = value
		default:
			return config{}, fmt.Errorf("config line %d: unknown setting %s.%s", lineNumber+1, section, key)
		}
	}
	if cfg.Password == "" {
		return config{}, errors.New("config: auth.password must not be empty")
	}
	if !filepath.IsAbs(cfg.DBPath) {
		cfg.DBPath = filepath.Join(filepath.Dir(path), cfg.DBPath)
	}
	return cfg, nil
}

// stripComment removes a trailing `#` comment from a config line, ignoring any
// `#` that appears inside a double-quoted value.
func stripComment(line string) string {
	quoted := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '\\':
			if quoted {
				i++
			}
		case '"':
			quoted = !quoted
		case '#':
			if !quoted {
				return line[:i]
			}
		}
	}
	return line
}

// databaseDSN turns a filesystem path into a driver DSN. The pragmas are all
// per-connection settings, so they have to travel in the DSN: database/sql
// opens further connections on demand, and running them once against a single
// pooled connection would leave the rest with a busy timeout of zero, failing
// concurrent writes immediately with SQLITE_BUSY. SQLite also ignores foreign
// keys unless they are switched on per connection, which would silently make
// the ON DELETE CASCADE on attachments a no-op.
func databaseDSN(path string) string {
	escaped := (&url.URL{Path: path}).EscapedPath()
	return "file:" + escaped +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
}

func initDB(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS pastes (
			code TEXT PRIMARY KEY,
			content TEXT NOT NULL,
			public INTEGER NOT NULL DEFAULT 0 CHECK (public IN (0, 1)),
			updated_at TEXT NOT NULL
		);
		CREATE INDEX IF NOT EXISTS pastes_updated_at ON pastes(updated_at DESC);
		CREATE TABLE IF NOT EXISTS attachments (
			id TEXT PRIMARY KEY,
			paste_code TEXT NOT NULL,
			original_name TEXT NOT NULL,
			stored_name TEXT NOT NULL UNIQUE,
			content_type TEXT NOT NULL,
			size INTEGER NOT NULL CHECK (size >= 0),
			is_image INTEGER NOT NULL CHECK (is_image IN (0, 1)),
			created_at TEXT NOT NULL,
			FOREIGN KEY (paste_code) REFERENCES pastes(code) ON DELETE CASCADE
		);
		CREATE INDEX IF NOT EXISTS attachments_paste_code ON attachments(paste_code);
	`)
	return err
}

// clientAddress identifies the caller for rate limiting. It deliberately uses
// the peer address rather than X-Forwarded-For, which a client can forge to
// get a fresh bucket for every attempt; behind a reverse proxy every caller
// collapses onto the proxy's address, which the global cap already covers.
func clientAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func validCode(code string) bool {
	return len(code) > 0 && len(code) <= 100 && codePattern.MatchString(code)
}

// maxContentBytes is the largest paste content accepted, measured after JSON
// decoding. JSON escaping can expand a byte up to six times (control
// characters become \u00XX), so the raw body is allowed to be correspondingly
// larger; the real limit is enforced on the decoded string in savePaste.
const maxContentBytes = 2 * 1024 * 1024

func decodeJSON(w http.ResponseWriter, r *http.Request, target any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 6*maxContentBytes+1024)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("invalid request: expected one JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// writeDecodeError reports an oversized body as 413 rather than dressing it up
// as a malformed request, which read like a client bug for a paste that was
// merely large.
func writeDecodeError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request is too large")
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		// Paste content and the rendered index depend on the session cookie,
		// so a shared cache or the back-forward cache could otherwise re-serve
		// a private paste to someone who is no longer authenticated. The
		// embedded assets are identical for everyone and stay cacheable.
		if !strings.HasPrefix(r.URL.Path, "/static/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
