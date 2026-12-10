package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mathieuHa/resticgui/internal/auth"
	"github.com/mathieuHa/resticgui/internal/secrets"
)

func TestStartAndClose(t *testing.T) {
	t.Setenv(secrets.KeyEnv, "")
	os.Unsetenv(secrets.KeyEnv)
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	r := gin.New()
	app, err := Start(context.Background(), Config{
		Database:     filepath.Join(dir, "v2.db"),
		KeyFile:      filepath.Join(dir, "resticgui.key"),
		ResticBin:    filepath.Join(dir, "no-restic-here"), // a missing restic does not stop the API
		Schedule:     true,
		AuthDisabled: true,
	}, r)
	require.NoError(t, err)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+BasePath+"/repositories", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `[]`, rec.Body.String())
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://rebind.example"+BasePath+"/repositories", nil))
	assert.Equal(t, http.StatusMisdirectedRequest, rec.Code, "without a login, only known host names")
	info, err := os.Stat(filepath.Join(dir, "resticgui.key"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	require.NoError(t, app.Close())
}

func startApp(t *testing.T, cfg Config) (*gin.Engine, *App, error) {
	t.Helper()
	t.Setenv(secrets.KeyEnv, "")
	os.Unsetenv(secrets.KeyEnv)
	gin.SetMode(gin.TestMode)
	if cfg.ResticBin == "" {
		cfg.ResticBin = filepath.Join(t.TempDir(), "no-restic-here")
	}
	r := gin.New()
	app, err := Start(context.Background(), cfg, r)
	return r, app, err
}

func get(r http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil))
	return rec
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(to, data, 0o600))
}

func TestStartImportsTheLegacyDatabaseOnce(t *testing.T) {
	dir := t.TempDir()
	legacyDB := filepath.Join(dir, "resticgui.db")
	copyFile(t, "../legacy/testdata/legacy-v0.1.10.db", legacyDB)
	cfg := Config{
		Database:       filepath.Join(dir, "resticgui.sqlite"),
		LegacyDatabase: legacyDB,
		KeyFile:        filepath.Join(dir, "resticgui.key"),
		AuthDisabled:   true,
	}

	r, app, err := startApp(t, cfg)
	require.NoError(t, err)
	var repos []RepositoryDTO
	require.NoError(t, json.Unmarshal(get(r, BasePath+"/repositories").Body.Bytes(), &repos))
	require.NotEmpty(t, repos)
	imported := len(repos)
	// remove one, which a second import would bring back
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "http://127.0.0.1"+BasePath+"/repositories/"+itoa(repos[0].ID), nil))
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.NoError(t, app.Close())

	r, app, err = startApp(t, cfg)
	require.NoError(t, err)
	defer app.Close()
	require.NoError(t, json.Unmarshal(get(r, BasePath+"/repositories").Body.Bytes(), &repos))
	assert.Len(t, repos, imported-1, "the legacy database is only imported into a new store")
}

func TestStartFailedImportLeavesNoStore(t *testing.T) {
	dir := t.TempDir()
	notLegacy := filepath.Join(dir, "resticgui.db")
	require.NoError(t, os.WriteFile(notLegacy, []byte("not a database"), 0o600))
	cfg := Config{
		Database:       filepath.Join(dir, "resticgui.sqlite"),
		LegacyDatabase: notLegacy,
		KeyFile:        filepath.Join(dir, "resticgui.key"),
	}
	_, _, err := startApp(t, cfg)
	require.Error(t, err)
	_, statErr := os.Stat(cfg.Database)
	assert.ErrorIs(t, statErr, os.ErrNotExist, "the next start must try the import again")
}

func TestStartWithAuth(t *testing.T) {
	dir := t.TempDir()
	hash, err := auth.HashPassword("correct horse")
	require.NoError(t, err)
	r, app, err := startApp(t, Config{
		Database: filepath.Join(dir, "resticgui.sqlite"),
		KeyFile:  filepath.Join(dir, "resticgui.key"),
		Username: "admin", PasswordHash: hash,
		Roots: []string{dir},
	})
	require.NoError(t, err)
	defer app.Close()
	assert.Equal(t, http.StatusUnauthorized, get(r, BasePath+"/repositories").Code)
	assert.Equal(t, http.StatusOK, get(r, BasePath+"/auth/session").Code)
}

func login(t *testing.T, r http.Handler, username, password string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1"+BasePath+"/auth/login", strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(rec, req)
	return rec
}

// Without a configured password, the API is never open by accident: the
// first start generates one, readable only by who can read the key.
func TestStartGeneratesAFirstPassword(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Database: filepath.Join(dir, "resticgui.sqlite"), KeyFile: filepath.Join(dir, "resticgui.key"), Username: "admin"}
	r, app, err := startApp(t, cfg)
	require.NoError(t, err)
	file := InitialPasswordFile(cfg.KeyFile)
	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	password := strings.TrimSpace(string(content))
	assert.GreaterOrEqual(t, len(password), 20)

	assert.Equal(t, http.StatusUnauthorized, get(r, BasePath+"/repositories").Code)
	assert.JSONEq(t, `{"auth_enabled":true,"authenticated":false,"initial_password_file":"`+file+`"}`, get(r, BasePath+"/auth/session").Body.String())
	assert.Equal(t, http.StatusUnauthorized, login(t, r, "admin", "guess").Code)
	rec := login(t, r, "admin", password)
	require.Equal(t, http.StatusNoContent, rec.Code)
	cookie := rec.Result().Cookies()[0]
	require.NoError(t, app.Close())

	// the same password after a restart, and the session lives on
	r, app, err = startApp(t, cfg)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+BasePath+"/repositories", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusOK, rec.Code, "sessions survive a restart")
	assert.Equal(t, http.StatusNoContent, login(t, r, "admin", password).Code)
	require.NoError(t, app.Close())

	require.NoError(t, os.Chmod(file, 0o644))
	_, _, err = startApp(t, cfg)
	assert.ErrorContains(t, err, "accessible by other users")
}

func TestStartWithAuthDisabled(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Database: filepath.Join(dir, "resticgui.sqlite"), KeyFile: filepath.Join(dir, "resticgui.key"), AuthDisabled: true}
	r, app, err := startApp(t, cfg)
	require.NoError(t, err)
	defer app.Close()
	assert.Equal(t, http.StatusOK, get(r, BasePath+"/repositories").Code)
	assert.NoFileExists(t, InitialPasswordFile(cfg.KeyFile))
}

func TestStartRejectsBadConfig(t *testing.T) {
	dir := t.TempDir()
	base := Config{Database: filepath.Join(dir, "resticgui.sqlite"), KeyFile: filepath.Join(dir, "resticgui.key")}

	relative := base
	relative.Roots = []string{"data"}
	_, _, err := startApp(t, relative)
	assert.Error(t, err)

	badHash := base
	badHash.Username, badHash.PasswordHash = "admin", "plaintext"
	_, _, err = startApp(t, badHash)
	assert.Error(t, err)
}

func TestRecovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Recovery())
	r.GET("/boom", func(*gin.Context) { panic("boom") })
	r.GET("/abort", func(*gin.Context) { panic(http.ErrAbortHandler) })

	rec := get(r, "/boom")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.JSONEq(t, `{"error":"internal error"}`, rec.Body.String())

	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { get(r, "/abort") },
		"the server must cut the connection of an aborted download")
}
