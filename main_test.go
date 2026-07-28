package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func testServer(t *testing.T) *server {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := initDB(db); err != nil {
		t.Fatal(err)
	}
	return &server{
		db:            db,
		config:        config{Password: "qwe123"},
		logins:        newLoginLimiter(),
		markdown:      newMarkdown(),
		attachmentDir: t.TempDir(),

		maxAttachmentBytes: defaultMaxAttachmentBytes,
		maxUploadBytes:     defaultMaxUploadBytes,
	}
}

func loginCookie(t *testing.T, s *server) *http.Cookie {
	t.Helper()
	response := httptest.NewRecorder()
	s.login(response, httptest.NewRequest(http.MethodPost, "/api/login",
		strings.NewReader(`{"password":"qwe123"}`)))
	cookies := response.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("login: no cookie set: %s", response.Body.String())
	}
	return cookies[0]
}

// attachmentUpload builds a multipart body of name/content pairs.
func attachmentUpload(t *testing.T, files ...string) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for i := 0; i < len(files); i += 2 {
		part, err := writer.CreateFormFile("files", files[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(files[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, writer.FormDataContentType()
}

func TestValidCode(t *testing.T) {
	for _, code := range []string{"abc", "abc-123", "0"} {
		if !validCode(code) {
			t.Errorf("%q should be valid", code)
		}
	}
	for _, code := range []string{"", "ABC", "a_b", "a/b", "hello world"} {
		if validCode(code) {
			t.Errorf("%q should be invalid", code)
		}
	}
}

func TestLoadConfigResolvesDatabaseBesideConfig(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "config.toml")
	err := os.WriteFile(configPath, []byte(`
[server]
address = "127.0.0.1:3948"
[database]
path = "paste.db"
[auth]
password = "test-password"
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(configDir, "paste.db")
	if cfg.DBPath != want {
		t.Fatalf("database path = %q, want %q", cfg.DBPath, want)
	}
}

func TestLoadConfigKeepsHashInQuotedValues(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.toml")
	err := os.WriteFile(configPath, []byte(`
# a leading comment
[server]
address = "127.0.0.1:3948" # trailing comment
[auth]
password = "a#b\"c"
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Password != `a#b"c` {
		t.Errorf("password = %q, want %q", cfg.Password, `a#b"c`)
	}
	if cfg.Address != "127.0.0.1:3948" {
		t.Errorf("address = %q", cfg.Address)
	}
}

func TestConcurrentSavesShareBusyTimeout(t *testing.T) {
	db, err := sql.Open("sqlite", databaseDSN(filepath.Join(t.TempDir(), "paste.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := initDB(db); err != nil {
		t.Fatal(err)
	}
	// Concurrent writers force the pool to open connections beyond the one
	// initDB used; without a DSN-level busy timeout these fail immediately
	// with SQLITE_BUSY rather than waiting for the write lock.
	errs := make(chan error, 8)
	for i := 0; i < cap(errs); i++ {
		go func(i int) {
			_, err := db.Exec(
				`INSERT INTO pastes(code, content, public, updated_at) VALUES (?, ?, 1, ?)`,
				"code-"+strconv.Itoa(i), strings.Repeat("x", 64*1024),
				time.Now().UTC().Format(time.RFC3339Nano),
			)
			errs <- err
		}(i)
	}
	for i := 0; i < cap(errs); i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSaveAcceptsHeavilyEscapedContentAndRejectsOversized(t *testing.T) {
	s := testServer(t)
	loginResponse := httptest.NewRecorder()
	s.login(loginResponse, httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"qwe123"}`)))
	cookie := loginResponse.Result().Cookies()[0]

	save := func(content string) int {
		encoded, err := json.Marshal(map[string]any{"content": content, "public": false})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPut, "/api/pastes/big", bytes.NewReader(encoded))
		request.SetPathValue("code", "big")
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		s.savePaste(response, request)
		return response.Code
	}

	// Every byte escapes to two, so this was previously rejected as 400
	// "request body too large" despite being well under the 2 MiB limit.
	if code := save(strings.Repeat(`"`, maxContentBytes-1)); code != http.StatusOK {
		t.Errorf("escaped paste under the limit: status = %d, want 200", code)
	}
	if code := save(strings.Repeat("x", maxContentBytes+1)); code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized paste: status = %d, want 413", code)
	}
}

func TestSessionCookieSecureFlag(t *testing.T) {
	newLogin := func(setting string, header string) *http.Cookie {
		s := testServer(t)
		s.config.SecureCookies = setting
		request := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"qwe123"}`))
		if header != "" {
			request.Header.Set("X-Forwarded-Proto", header)
		}
		response := httptest.NewRecorder()
		s.login(response, request)
		return response.Result().Cookies()[0]
	}

	for _, test := range []struct {
		setting, forwardedProto string
		want                    bool
	}{
		{"auto", "", false},
		{"auto", "https", true},
		{"auto", "HTTPS", true},
		{"always", "", true},
		{"never", "https", false},
	} {
		if got := newLogin(test.setting, test.forwardedProto).Secure; got != test.want {
			t.Errorf("secure_cookies=%q proto=%q: Secure = %v, want %v",
				test.setting, test.forwardedProto, got, test.want)
		}
	}
}

func TestLoginRateLimit(t *testing.T) {
	s := testServer(t)
	attempt := func(password, remoteAddr string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/login",
			strings.NewReader(`{"password":"`+password+`"}`))
		request.RemoteAddr = remoteAddr
		response := httptest.NewRecorder()
		s.login(response, request)
		return response
	}

	for i := 0; i < maxLoginFailures; i++ {
		if code := attempt("wrong", "10.0.0.1:1234").Code; code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i, code)
		}
	}
	blocked := attempt("wrong", "10.0.0.1:5678")
	if blocked.Code != http.StatusTooManyRequests {
		t.Errorf("blocked attempt: status = %d, want 429", blocked.Code)
	}
	if blocked.Header().Get("Retry-After") == "" {
		t.Error("blocked attempt: no Retry-After header")
	}
	// The correct password is refused too, otherwise the cap would not slow
	// an attacker down at all.
	if code := attempt("qwe123", "10.0.0.1:9999").Code; code != http.StatusTooManyRequests {
		t.Errorf("blocked correct password: status = %d, want 429", code)
	}
	// A different client is unaffected while the global cap is far away.
	if code := attempt("qwe123", "10.0.0.2:1234").Code; code != http.StatusOK {
		t.Errorf("other client: status = %d, want 200", code)
	}
}

func TestLoginLimiterForgetsAfterWindow(t *testing.T) {
	limiter := newLoginLimiter()
	start := time.Now()
	for i := 0; i < maxLoginFailures; i++ {
		limiter.recordFailure("10.0.0.1", start)
	}
	if allowed, _ := limiter.allow("10.0.0.1", start); allowed {
		t.Error("client should be blocked immediately after hitting the cap")
	}
	later := start.Add(loginFailureWindow + time.Second)
	if allowed, _ := limiter.allow("10.0.0.1", later); !allowed {
		t.Error("client should be allowed once the window has passed")
	}
	if len(limiter.clients) != 0 {
		t.Errorf("expired records were not pruned: %d left", len(limiter.clients))
	}
}

func TestPasswordWarnings(t *testing.T) {
	local := "127.0.0.1:3948"
	if got := passwordWarnings(config{Password: "a-long-enough-password", Address: "0.0.0.0:3948"}); len(got) != 0 {
		t.Errorf("strong password: got warnings %q, want none", got)
	}
	if got := passwordWarnings(config{Password: defaultPassword, Address: local}); len(got) != 2 {
		t.Errorf("default password: got %d warnings %q, want 2", len(got), got)
	}
	// The exposed-address note is added only alongside a password warning.
	if got := passwordWarnings(config{Password: defaultPassword, Address: "0.0.0.0:3948"}); len(got) != 3 {
		t.Errorf("default password on a public address: got %d warnings %q, want 3", len(got), got)
	}
	if got := passwordWarnings(config{Password: "short", Address: local}); len(got) != 1 {
		t.Errorf("short password: got %d warnings %q, want 1", len(got), got)
	}
}

func TestUnknownPathsReturnNotFound(t *testing.T) {
	s := testServer(t)
	index, err := template.ParseFS(webFS, "web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	s.index = index
	routes := s.routes()

	for path, want := range map[string]int{
		"/":                      http.StatusOK,
		"/p/hello":               http.StatusOK,
		"/p/hello/extra":         http.StatusNotFound,
		"/favicon.ico":           http.StatusMovedPermanently,
		"/totally-made-up":       http.StatusNotFound,
		"/api/pastes":            http.StatusUnauthorized,
		"/static/style.css":      http.StatusOK,
		"/static/app.js":         http.StatusOK,
		"/static/favicon.ico":    http.StatusOK,
		"/static/web/style.css":  http.StatusNotFound,
		"/static/index.html":     http.StatusNotFound,
		"/static/web/index.html": http.StatusNotFound,
	} {
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != want {
			t.Errorf("GET %s: status = %d, want %d", path, response.Code, want)
		}
	}
}

func TestSessionDependentResponsesAreNotCached(t *testing.T) {
	s := testServer(t)
	index, err := template.ParseFS(webFS, "web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	s.index = index
	routes := s.routes()

	for path, want := range map[string]string{
		"/":                   "no-store",
		"/p/hello":            "no-store",
		"/api/pastes/latest":  "no-store",
		"/api/pastes":         "no-store",
		"/api/pastes/missing": "no-store",
		"/static/style.css":   "",
	} {
		response := httptest.NewRecorder()
		routes.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if got := response.Header().Get("Cache-Control"); got != want {
			t.Errorf("GET %s: Cache-Control = %q, want %q", path, got, want)
		}
	}
}

func TestRenderMarkdownLinks(t *testing.T) {
	s := testServer(t)
	for _, test := range []struct {
		name, source string
		want         []string
		notWant      []string
	}{
		{
			name:   "inline link opens in a new tab",
			source: "[example](https://example.com)",
			want:   []string{`target="_blank"`, `rel="noopener noreferrer"`, `href="https://example.com"`},
		},
		{
			name:   "autolinked url opens in a new tab",
			source: "see https://example.com for more",
			want:   []string{`target="_blank"`, `rel="noopener noreferrer"`},
		},
		{
			// The old string rewrite worked on rendered HTML, so anything that
			// merely looked like a link tag was at risk of being rewritten.
			name:    "link syntax inside a code span is left alone",
			source:  "`<a href=\"https://example.com\">x</a>`",
			want:    []string{"&lt;a href="},
			notWant: []string{`target="_blank"`},
		},
		{
			name:    "raw html is not passed through",
			source:  `<a href="https://example.com">x</a>`,
			notWant: []string{`<a href="https://example.com">`},
		},
		{
			name:    "javascript urls are stripped",
			source:  "[x](javascript:alert(1))",
			notWant: []string{"javascript:"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			html := s.renderMarkdown(test.source)
			for _, want := range test.want {
				if !strings.Contains(html, want) {
					t.Errorf("missing %q in:\n%s", want, html)
				}
			}
			for _, notWant := range test.notWant {
				if strings.Contains(html, notWant) {
					t.Errorf("unexpected %q in:\n%s", notWant, html)
				}
			}
		})
	}
}

func TestUnparsableTimestampIsReportedAsZero(t *testing.T) {
	s := testServer(t)
	if _, err := s.db.Exec(
		`INSERT INTO pastes(code, content, public, updated_at) VALUES (?, ?, 1, ?)`,
		"odd", "hello", "not a timestamp",
	); err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/api/pastes/odd", nil)
	request.SetPathValue("code", "odd")
	response := httptest.NewRecorder()
	s.getPaste(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	var got paste
	if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if !got.UpdatedAt.IsZero() {
		t.Errorf("updated_at = %v, want the zero time", got.UpdatedAt)
	}
}

func TestPrivatePasteRequiresLogin(t *testing.T) {
	s := testServer(t)
	_, err := s.db.Exec(
		`INSERT INTO pastes(code, content, public, updated_at) VALUES (?, ?, 0, ?)`,
		"secret", "hidden", time.Now().UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		t.Fatal(err)
	}

	request := httptest.NewRequest(http.MethodGet, "/api/pastes/secret", nil)
	request.SetPathValue("code", "secret")
	response := httptest.NewRecorder()
	s.getPaste(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("got status %d, want 404", response.Code)
	}
}

func TestListPastesRequiresLogin(t *testing.T) {
	s := testServer(t)
	response := httptest.NewRecorder()
	s.listPastes(response, httptest.NewRequest(http.MethodGet, "/api/pastes", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", response.Code)
	}
}

func TestListPastesNewestFirstAndPaginates(t *testing.T) {
	s := testServer(t)
	for i := 0; i < pastesPerPage+3; i++ {
		_, err := s.db.Exec(
			`INSERT INTO pastes(code, content, public, updated_at) VALUES (?, ?, ?, ?)`,
			fmt.Sprintf("paste-%02d", i), "", i%2,
			time.Date(2026, time.January, 1, 0, i, 0, 0, time.UTC).Format(time.RFC3339Nano),
		)
		if err != nil {
			t.Fatal(err)
		}
	}

	loginResponse := httptest.NewRecorder()
	s.login(loginResponse, httptest.NewRequest(http.MethodPost, "/api/login",
		strings.NewReader(`{"password":"qwe123"}`)))
	cookie := loginResponse.Result().Cookies()[0]

	type listResponse struct {
		Pastes     []pasteSummary `json:"pastes"`
		Page       int            `json:"page"`
		TotalPages int            `json:"total_pages"`
		Total      int            `json:"total"`
	}
	list := func(page string) listResponse {
		request := httptest.NewRequest(http.MethodGet, "/api/pastes?page="+page, nil)
		request.AddCookie(cookie)
		response := httptest.NewRecorder()
		s.listPastes(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("page %s: status = %d: %s", page, response.Code, response.Body.String())
		}
		var got listResponse
		if err := json.NewDecoder(response.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	first := list("1")
	if len(first.Pastes) != pastesPerPage || first.Pastes[0].Code != "paste-22" ||
		first.Pastes[pastesPerPage-1].Code != "paste-03" {
		t.Fatalf("unexpected first page: %+v", first.Pastes)
	}
	if first.Total != 23 || first.TotalPages != 2 || first.Page != 1 {
		t.Fatalf("unexpected pagination: %+v", first)
	}
	if first.Pastes[0].Public {
		t.Error("private pastes should be included for authenticated users")
	}

	second := list("2")
	if len(second.Pastes) != 3 || second.Pastes[0].Code != "paste-02" ||
		second.Pastes[2].Code != "paste-00" {
		t.Fatalf("unexpected second page: %+v", second.Pastes)
	}
}

func TestListPastesRejectsInvalidPage(t *testing.T) {
	s := testServer(t)
	loginResponse := httptest.NewRecorder()
	s.login(loginResponse, httptest.NewRequest(http.MethodPost, "/api/login",
		strings.NewReader(`{"password":"qwe123"}`)))

	request := httptest.NewRequest(http.MethodGet, "/api/pastes?page=zero", nil)
	request.AddCookie(loginResponse.Result().Cookies()[0])
	response := httptest.NewRecorder()
	s.listPastes(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
}

func TestDeletePaste(t *testing.T) {
	s := testServer(t)
	if _, err := s.db.Exec(
		`INSERT INTO pastes(code, content, public, updated_at) VALUES (?, ?, 1, ?)`,
		"doomed", "bye", time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	loginResponse := httptest.NewRecorder()
	s.login(loginResponse, httptest.NewRequest(http.MethodPost, "/api/login",
		strings.NewReader(`{"password":"qwe123"}`)))
	cookie := loginResponse.Result().Cookies()[0]

	del := func(code string, withCookie bool) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodDelete, "/api/pastes/"+url.PathEscape(code), nil)
		request.SetPathValue("code", code)
		if withCookie {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		s.deletePaste(response, request)
		return response
	}

	if got := del("doomed", false); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous delete: status = %d, want 401", got.Code)
	}
	if got := del("doomed", true); got.Code != http.StatusOK {
		t.Fatalf("delete: status = %d: %s", got.Code, got.Body.String())
	}

	var remaining int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pastes WHERE code = ?`, "doomed").Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("paste still present after delete")
	}

	// A repeat of the same request must not report success for a row that is
	// no longer there.
	if got := del("doomed", true); got.Code != http.StatusNotFound {
		t.Errorf("second delete: status = %d, want 404", got.Code)
	}
	if got := del("Not A Code", true); got.Code != http.StatusBadRequest {
		t.Errorf("invalid code: status = %d, want 400", got.Code)
	}
}

func TestLoginAndSave(t *testing.T) {
	s := testServer(t)
	loginRequest := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"qwe123"}`))
	loginResponse := httptest.NewRecorder()
	s.login(loginResponse, loginRequest)
	if loginResponse.Code != http.StatusOK {
		t.Fatalf("login status = %d", loginResponse.Code)
	}
	cookie := loginResponse.Result().Cookies()[0]

	saveRequest := httptest.NewRequest(http.MethodPut, "/api/pastes/hello", strings.NewReader(`{"content":"hello","public":true}`))
	saveRequest.SetPathValue("code", "hello")
	saveRequest.AddCookie(cookie)
	saveResponse := httptest.NewRecorder()
	s.savePaste(saveResponse, saveRequest)
	if saveResponse.Code != http.StatusOK {
		t.Fatalf("save status = %d: %s", saveResponse.Code, saveResponse.Body.String())
	}

	var saved paste
	if err := json.NewDecoder(saveResponse.Body).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if saved.Code != "hello" || !saved.Public || saved.Content != "hello" {
		t.Fatalf("unexpected paste: %+v", saved)
	}
}

func TestAttachmentsUploadDownloadRemoveAndPasteCleanup(t *testing.T) {
	s := testServer(t)
	if _, err := s.db.Exec(
		`INSERT INTO pastes(code, content, public, updated_at) VALUES (?, ?, 1, ?)`,
		"files", "with files", time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	loginResponse := httptest.NewRecorder()
	s.login(loginResponse, httptest.NewRequest(http.MethodPost, "/api/login",
		strings.NewReader(`{"password":"qwe123"}`)))
	cookie := loginResponse.Result().Cookies()[0]

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	imagePart, err := writer.CreateFormFile("files", "picture.png")
	if err != nil {
		t.Fatal(err)
	}
	// PNG signature is enough for content sniffing; the test does not need a
	// complete decodable image to exercise storage and classification.
	_, _ = imagePart.Write([]byte("\x89PNG\r\n\x1a\n"))
	filePart, err := writer.CreateFormFile("files", "../notes.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = filePart.Write([]byte("hello"))
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	uploadRequest := httptest.NewRequest(http.MethodPost, "/api/pastes/files/attachments", &body)
	uploadRequest.Header.Set("Content-Type", writer.FormDataContentType())
	uploadRequest.SetPathValue("code", "files")
	uploadRequest.AddCookie(cookie)
	uploadResponse := httptest.NewRecorder()
	s.uploadAttachments(uploadResponse, uploadRequest)
	if uploadResponse.Code != http.StatusCreated {
		t.Fatalf("upload: status = %d: %s", uploadResponse.Code, uploadResponse.Body.String())
	}
	var uploaded []attachment
	if err := json.NewDecoder(uploadResponse.Body).Decode(&uploaded); err != nil {
		t.Fatal(err)
	}
	if len(uploaded) != 2 || !uploaded[0].Image || uploaded[1].Image {
		t.Fatalf("unexpected attachments: %+v", uploaded)
	}
	if uploaded[1].Name != "notes.txt" {
		t.Errorf("filename = %q, want notes.txt", uploaded[1].Name)
	}

	downloadRequest := httptest.NewRequest(http.MethodGet, "/api/pastes/files/attachments/"+uploaded[1].ID, nil)
	downloadRequest.SetPathValue("code", "files")
	downloadRequest.SetPathValue("id", uploaded[1].ID)
	downloadResponse := httptest.NewRecorder()
	s.downloadAttachment(downloadResponse, downloadRequest)
	if downloadResponse.Code != http.StatusOK || downloadResponse.Body.String() != "hello" {
		t.Fatalf("download: status = %d body = %q", downloadResponse.Code, downloadResponse.Body.String())
	}
	if got := downloadResponse.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment;") {
		t.Errorf("Content-Disposition = %q, want attachment", got)
	}

	removeRequest := httptest.NewRequest(http.MethodDelete, downloadRequest.URL.String(), nil)
	removeRequest.SetPathValue("code", "files")
	removeRequest.SetPathValue("id", uploaded[1].ID)
	removeRequest.AddCookie(cookie)
	removeResponse := httptest.NewRecorder()
	s.deleteAttachment(removeResponse, removeRequest)
	if removeResponse.Code != http.StatusOK {
		t.Fatalf("remove attachment: status = %d: %s", removeResponse.Code, removeResponse.Body.String())
	}
	if _, err := os.Stat(filepath.Join(s.attachmentDir, uploaded[1].ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("removed attachment remains on disk: %v", err)
	}

	deleteRequest := httptest.NewRequest(http.MethodDelete, "/api/pastes/files", nil)
	deleteRequest.SetPathValue("code", "files")
	deleteRequest.AddCookie(cookie)
	deleteResponse := httptest.NewRecorder()
	s.deletePaste(deleteResponse, deleteRequest)
	if deleteResponse.Code != http.StatusOK {
		t.Fatalf("delete paste: status = %d: %s", deleteResponse.Code, deleteResponse.Body.String())
	}
	if _, err := os.Stat(filepath.Join(s.attachmentDir, uploaded[0].ID)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("paste attachment remains on disk: %v", err)
	}
	var metadata int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM attachments WHERE paste_code = 'files'`).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	if metadata != 0 {
		t.Errorf("%d attachment rows remain after paste deletion", metadata)
	}
}

func TestPrivateAttachmentRequiresLogin(t *testing.T) {
	s := testServer(t)
	if _, err := s.db.Exec(
		`INSERT INTO pastes(code, content, public, updated_at) VALUES ('secret-file', '', 0, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.attachmentDir, "0123456789abcdef0123456789abcdef"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`
		INSERT INTO attachments
			(id, paste_code, original_name, stored_name, content_type, size, is_image, created_at)
		VALUES (?, 'secret-file', 'secret.txt', ?, 'text/plain', 6, 0, ?)`,
		"0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef",
		time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/api/pastes/secret-file/attachments/0123456789abcdef0123456789abcdef", nil)
	request.SetPathValue("code", "secret-file")
	request.SetPathValue("id", "0123456789abcdef0123456789abcdef")
	response := httptest.NewRecorder()
	s.downloadAttachment(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("anonymous private download: status = %d, want 404", response.Code)
	}
}

func TestAttachmentMutationsRequireLogin(t *testing.T) {
	s := testServer(t)
	if _, err := s.db.Exec(
		`INSERT INTO pastes(code, content, public, updated_at) VALUES ('open', '', 1, ?)`,
		time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatal(err)
	}
	// The paste itself is public, so only the missing session should stop these.
	body, contentType := attachmentUpload(t, "notes.txt", "hello")
	upload := httptest.NewRequest(http.MethodPost, "/api/pastes/open/attachments", body)
	upload.Header.Set("Content-Type", contentType)
	upload.SetPathValue("code", "open")
	uploadResponse := httptest.NewRecorder()
	s.uploadAttachments(uploadResponse, upload)
	if uploadResponse.Code != http.StatusUnauthorized {
		t.Errorf("anonymous upload: status = %d, want 401", uploadResponse.Code)
	}

	id := "0123456789abcdef0123456789abcdef"
	remove := httptest.NewRequest(http.MethodDelete, "/api/pastes/open/attachments/"+id, nil)
	remove.SetPathValue("code", "open")
	remove.SetPathValue("id", id)
	removeResponse := httptest.NewRecorder()
	s.deleteAttachment(removeResponse, remove)
	if removeResponse.Code != http.StatusUnauthorized {
		t.Errorf("anonymous delete: status = %d, want 401", removeResponse.Code)
	}
}

func TestAttachmentSizeLimits(t *testing.T) {
	for _, test := range []struct {
		name            string
		attachmentLimit int64
		uploadLimit     int64
		want            string
	}{
		{"per file", 4, 1 << 20, "per-file limit"},
		{"whole upload", 1 << 20, 8, "total limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := testServer(t)
			s.maxAttachmentBytes, s.maxUploadBytes = test.attachmentLimit, test.uploadLimit
			if _, err := s.db.Exec(
				`INSERT INTO pastes(code, content, public, updated_at) VALUES ('big', '', 1, ?)`,
				time.Now().UTC().Format(time.RFC3339Nano),
			); err != nil {
				t.Fatal(err)
			}
			cookie := loginCookie(t, s)
			body, contentType := attachmentUpload(t, "big.txt", strings.Repeat("x", 64))
			request := httptest.NewRequest(http.MethodPost, "/api/pastes/big/attachments", body)
			request.Header.Set("Content-Type", contentType)
			request.SetPathValue("code", "big")
			request.AddCookie(cookie)
			response := httptest.NewRecorder()
			s.uploadAttachments(response, request)
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413: %s", response.Code, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), test.want) {
				t.Errorf("error %s, want it to mention %q", response.Body.String(), test.want)
			}
			// A rejected upload must not leave partial files behind.
			entries, err := os.ReadDir(s.attachmentDir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 0 {
				t.Errorf("%d files left in the attachment directory after a rejected upload", len(entries))
			}
		})
	}
}

func TestUploadToDeletedPasteIsRejected(t *testing.T) {
	s := testServer(t)
	cookie := loginCookie(t, s)
	body, contentType := attachmentUpload(t, "notes.txt", "hello")
	request := httptest.NewRequest(http.MethodPost, "/api/pastes/gone/attachments", body)
	request.Header.Set("Content-Type", contentType)
	request.SetPathValue("code", "gone")
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	s.uploadAttachments(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.Code, response.Body.String())
	}
	entries, err := os.ReadDir(s.attachmentDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("%d files left in the attachment directory", len(entries))
	}
}
