package main

import (
	"bytes"
	"clustta/internal/studio_users_service"
	"clustta/internal/utils"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/jmoiron/sqlx"
	_ "github.com/mattn/go-sqlite3"
)

func setupStudioLogoTestDB(t *testing.T) (UserInfo, UserInfo) {
	t.Helper()
	prevConfig := CONFIG
	t.Cleanup(func() { CONFIG = prevConfig })
	CONFIG.StudioUsersDB = filepath.Join(t.TempDir(), "studio_users.db")
	CONFIG.ServerName = "TestStudio"

	if err := studio_users_service.InitDB(CONFIG.StudioUsersDB); err != nil {
		t.Fatalf("InitDB: %v", err)
	}

	db, err := sqlx.Open("sqlite3", CONFIG.StudioUsersDB)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	tx, err := db.Beginx()
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()

	adminRole, err := studio_users_service.GetRoleByName(tx, "admin")
	if err != nil {
		t.Fatalf("get admin role: %v", err)
	}
	artistRole, err := studio_users_service.GetRoleByName(tx, "user")
	if err != nil {
		t.Fatalf("get user role: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO "user" (id, mtime, first_name, last_name, username, email, password, role_id) VALUES ('u-admin', 1, 'Ad', 'Min', 'admin', 'admin@example.com', 'hash', ?)`, adminRole.Id); err != nil {
		t.Fatalf("insert admin user: %v", err)
	}
	if _, err := tx.Exec(`INSERT INTO "user" (id, mtime, first_name, last_name, username, email, password, role_id) VALUES ('u-artist', 1, 'Ar', 'Tist', 'artist', 'artist@example.com', 'hash', ?)`, artistRole.Id); err != nil {
		t.Fatalf("insert artist user: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	admin := UserInfo{Id: "u-admin", Email: "admin@example.com", Username: "admin", FirstName: "Ad", LastName: "Min"}
	artist := UserInfo{Id: "u-artist", Email: "artist@example.com", Username: "artist", FirstName: "Ar", LastName: "Tist"}
	return admin, artist
}

func makeStudioTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: 50, G: 130, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeStudioTestJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: 220, G: 120, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeStudioLogoUploadReq(t *testing.T, filename string, data []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("logo", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/studio/logo", &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestStudioLogoHandlers(t *testing.T) {
	admin, artist := setupStudioLogoTestDB(t)

	// Unauthenticated GET returns 404 when no logo exists.
	rr := httptest.NewRecorder()
	GetStudioLogoHandler(rr, httptest.NewRequest(http.MethodGet, "/studio/logo", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing logo GET status = %d, want 404", rr.Code)
	}

	// Non-admin POST and DELETE return 403.
	rr = httptest.NewRecorder()
	UploadStudioLogoHandler(rr, withStudioUser(makeStudioLogoUploadReq(t, "logo.png", makeStudioTestPNG(t, 64, 64)), artist))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("artist POST status = %d, want 403", rr.Code)
	}

	rr = httptest.NewRecorder()
	DeleteStudioLogoHandler(rr, withStudioUser(httptest.NewRequest(http.MethodDelete, "/studio/logo", nil), artist))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("artist DELETE status = %d, want 403", rr.Code)
	}

	// SVG rejected with 400.
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><circle r="10"/></svg>`)
	rr = httptest.NewRecorder()
	UploadStudioLogoHandler(rr, withStudioUser(makeStudioLogoUploadReq(t, "logo.svg", svg), admin))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("svg POST status = %d, want 400", rr.Code)
	}

	// Oversized upload rejected with 413.
	oversized := bytes.Repeat([]byte{0x02}, utils.MaxStudioLogoUploadBytes+1024)
	rr = httptest.NewRecorder()
	UploadStudioLogoHandler(rr, withStudioUser(makeStudioLogoUploadReq(t, "big.png", oversized), admin))
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized POST status = %d, want 413", rr.Code)
	}

	// Valid PNG upload resized to 256x256 PNG.
	rr = httptest.NewRecorder()
	UploadStudioLogoHandler(rr, withStudioUser(makeStudioLogoUploadReq(t, "logo.png", makeStudioTestPNG(t, 500, 250)), admin))
	if rr.Code != http.StatusOK {
		t.Fatalf("png POST status = %d: %s", rr.Code, rr.Body.String())
	}
	var uploadResp studioLogoMetaResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &uploadResp); err != nil {
		t.Fatalf("decode upload resp: %v", err)
	}
	if !uploadResp.HasLogo || uploadResp.LogoMTime <= 0 {
		t.Fatalf("unexpected upload meta: %+v", uploadResp)
	}

	// Unauthenticated GET returns 256x256 PNG with ETag.
	rr = httptest.NewRecorder()
	GetStudioLogoHandler(rr, httptest.NewRequest(http.MethodGet, "/studio/logo", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET logo status = %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", ct)
	}
	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("missing ETag")
	}
	decoded, err := png.Decode(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	if decoded.Bounds().Dx() != utils.StudioLogoSize || decoded.Bounds().Dy() != utils.StudioLogoSize {
		t.Fatalf("dimensions = %dx%d, want %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy(), utils.StudioLogoSize, utils.StudioLogoSize)
	}

	// Matching If-None-Match returns 304.
	req := httptest.NewRequest(http.MethodGet, "/studio/logo", nil)
	req.Header.Set("If-None-Match", etag)
	rr = httptest.NewRecorder()
	GetStudioLogoHandler(rr, req)
	if rr.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rr.Code)
	}

	// Replacing with JPEG advances logo_mtime.
	rr = httptest.NewRecorder()
	UploadStudioLogoHandler(rr, withStudioUser(makeStudioLogoUploadReq(t, "logo.jpg", makeStudioTestJPEG(t, 200, 400)), admin))
	if rr.Code != http.StatusOK {
		t.Fatalf("jpeg POST status = %d: %s", rr.Code, rr.Body.String())
	}
	var replaceResp studioLogoMetaResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &replaceResp); err != nil {
		t.Fatalf("decode replace resp: %v", err)
	}
	if replaceResp.LogoMTime <= uploadResp.LogoMTime {
		t.Fatalf("logo_mtime did not advance: got %d, prev %d", replaceResp.LogoMTime, uploadResp.LogoMTime)
	}

	// GET /studio-info exposes has_logo and logo_mtime.
	rr = httptest.NewRecorder()
	GetStudioInfoHandler(rr, httptest.NewRequest(http.MethodGet, "/studio-info", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("studio-info status = %d", rr.Code)
	}
	var info StudioInfoResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode studio-info: %v", err)
	}
	if !info.HasLogo || info.LogoMTime != replaceResp.LogoMTime {
		t.Fatalf("unexpected studio-info logo meta: has_logo=%v logo_mtime=%d", info.HasLogo, info.LogoMTime)
	}

	// DELETE is idempotent and clears metadata.
	for i := 0; i < 2; i++ {
		rr = httptest.NewRecorder()
		DeleteStudioLogoHandler(rr, withStudioUser(httptest.NewRequest(http.MethodDelete, "/studio/logo", nil), admin))
		if rr.Code != http.StatusOK {
			t.Fatalf("DELETE attempt %d status = %d: %s", i+1, rr.Code, rr.Body.String())
		}
	}

	rr = httptest.NewRecorder()
	GetStudioInfoHandler(rr, httptest.NewRequest(http.MethodGet, "/studio-info", nil))
	if err := json.Unmarshal(rr.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode studio-info after delete: %v", err)
	}
	if info.HasLogo || info.LogoMTime != 0 {
		t.Fatalf("expected cleared logo meta after delete, got has_logo=%v logo_mtime=%d", info.HasLogo, info.LogoMTime)
	}
}
