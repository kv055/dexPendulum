package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"dexmonitor/internal/appsettings"
)

// fakeSettingsStore is an in-memory appsettings.Store. Secrets are stored
// with an "enc:" prefix to prove the handler requested encryption.
type fakeSettingsStore struct {
	rows   map[string]appsettings.Setting
	setErr error
	getErr error
}

func newFakeSettingsStore() *fakeSettingsStore {
	return &fakeSettingsStore{rows: map[string]appsettings.Setting{}}
}

func (f *fakeSettingsStore) EnsureSchema(ctx context.Context) error { return nil }

func (f *fakeSettingsStore) GetAll(ctx context.Context) (map[string]appsettings.Setting, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	out := make(map[string]appsettings.Setting, len(f.rows))
	for k, v := range f.rows {
		out[k] = v
	}
	return out, nil
}

func (f *fakeSettingsStore) Set(ctx context.Context, key, value string, encrypt bool, actor string) error {
	if f.setErr != nil {
		return f.setErr
	}
	if encrypt {
		value = "enc:" + value
	}
	f.rows[key] = appsettings.Setting{Value: value, Encrypted: encrypt, UpdatedBy: actor}
	return nil
}

func (f *fakeSettingsStore) SeedMissing(ctx context.Context, fields map[string]appsettings.Field, getenv func(string) string, actor string) (int, error) {
	return 0, nil
}

func useFakeSettingsStore(t *testing.T, store *fakeSettingsStore) {
	t.Helper()
	appSettingsStore = store
	t.Cleanup(func() { appSettingsStore = nil })
}

func decodeAppSettingsBody(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return decoded
}

func TestHandleAppSettingsGetReadOnly(t *testing.T) {
	t.Setenv("SETTINGS_ENV_FILE", "")
	t.Setenv("PUBLIC_HOSTNAME", "host.example.com")
	t.Setenv("TELEGRAM_BOT_TOKEN", "shh")

	req := httptest.NewRequest(http.MethodGet, "/api/app-settings", nil)
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	decoded := decodeAppSettingsBody(t, recorder.Body.Bytes())
	if decoded["writableFile"] != false {
		t.Errorf("writableFile = %v, want false", decoded["writableFile"])
	}
	if decoded["db"] != false {
		t.Errorf("db = %v, want false without store", decoded["db"])
	}
	fileKeys, _ := decoded["fileKeys"].([]any)
	found := false
	for _, k := range fileKeys {
		if k == "PUBLIC_HOSTNAME" {
			found = true
		}
	}
	if !found {
		t.Errorf("fileKeys missing PUBLIC_HOSTNAME: %v", decoded["fileKeys"])
	}
	values, ok := decoded["values"].(map[string]any)
	if !ok {
		t.Fatalf("values missing: %v", decoded)
	}
	if values["PUBLIC_HOSTNAME"] != "host.example.com" {
		t.Errorf("PUBLIC_HOSTNAME = %v", values["PUBLIC_HOSTNAME"])
	}
	if values["TELEGRAM_BOT_TOKEN"] != "***" {
		t.Errorf("secret not masked: %v", values["TELEGRAM_BOT_TOKEN"])
	}
	schema, ok := decoded["schema"].(map[string]any)
	if !ok || len(schema) == 0 {
		t.Errorf("schema missing: %v", decoded)
	}
}

func TestHandleAppSettingsPutRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("PUBLIC_HOSTNAME=old.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SETTINGS_ENV_FILE", path)

	req := httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"PUBLIC_HOSTNAME":"new.example.com"}}`))
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	decoded := decodeAppSettingsBody(t, recorder.Body.Bytes())
	updated, _ := decoded["updated"].([]any)
	if len(updated) != 1 || updated[0] != "PUBLIC_HOSTNAME" {
		t.Errorf("updated = %v", decoded["updated"])
	}
	if decoded["fileSynced"] != true {
		t.Errorf("fileSynced = %v, want true with mount", decoded["fileSynced"])
	}
	restart, _ := decoded["restart"].([]any)
	if len(restart) == 0 {
		t.Errorf("restart empty: %v", decoded)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "PUBLIC_HOSTNAME=new.example.com") {
		t.Errorf("file not updated:\n%s", raw)
	}
}

func TestHandleAppSettingsPutWritesBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	original := "PUBLIC_HOSTNAME=old.example.com\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SETTINGS_ENV_FILE", path)

	req := httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"PUBLIC_HOSTNAME":"new.example.com"}}`))
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	backup, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatalf("read backup: %v", err)
	}
	if string(backup) != original {
		t.Errorf("backup = %q, want original %q", backup, original)
	}
}

func TestHandleAppSettingsPutRejects(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("PUBLIC_HOSTNAME=a.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SETTINGS_ENV_FILE", path)

	for name, body := range map[string]string{
		"unknown key":  `{"values":{"NOPE_UNKNOWN":"x"}}`,
		"bad value":    `{"values":{"PAYMENT_EMAIL_MODE":"yolo"}}`,
		"empty values": `{"values":{}}`,
	} {
		req := httptest.NewRequest(http.MethodPut, "/api/app-settings", strings.NewReader(body))
		recorder := httptest.NewRecorder()
		handleAppSettings(recorder, req)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", name, recorder.Code)
		}
	}

	// Unconfigured file → 501, not 500.
	t.Setenv("SETTINGS_ENV_FILE", "")
	req := httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"PUBLIC_HOSTNAME":"x.example.com"}}`))
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)
	if recorder.Code != http.StatusNotImplemented {
		t.Errorf("unconfigured: status = %d, want 501", recorder.Code)
	}
}

func TestHandleAppSettingsCrossServiceKeysRequireMount(t *testing.T) {
	// Cross-service settings owned by taker-controller, fiat-controller,
	// unified-api, or unified-snapshot must not be silently written only to
	// Postgres while those services continue reading .env. Without a writable
	// SETTINGS_ENV_FILE they are reported in fileKeys and rejected with 501.
	t.Setenv("SETTINGS_ENV_FILE", "")
	store := newFakeSettingsStore()
	useFakeSettingsStore(t, store)

	getRec := httptest.NewRecorder()
	handleAppSettings(getRec, httptest.NewRequest(http.MethodGet, "/api/app-settings", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status = %d", getRec.Code)
	}
	decoded := decodeAppSettingsBody(t, getRec.Body.Bytes())
	fileKeys, _ := decoded["fileKeys"].([]any)
	fileKeySet := map[string]bool{}
	for _, k := range fileKeys {
		if s, ok := k.(string); ok {
			fileKeySet[s] = true
		}
	}
	for _, key := range []string{
		"ENABLE_AUTOMATED_TRADEFLOW_WORKERS",
		"PUSHPUSH_NOTIFY_SECRET",
		"PUSHPUSH_DEX_RELEASE_TOKEN",
		"TELEGRAM_WEBHOOK_SECRET",
		"SCRAPING_ENABLED",
		"SNAPSHOT_INTERVAL_MIN",
	} {
		if !fileKeySet[key] {
			t.Errorf("expected cross-service key %q to be file-backed", key)
		}
	}

	req := httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"ENABLE_AUTOMATED_TRADEFLOW_WORKERS":"true","SCRAPING_ENABLED":"true"}}`))
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)
	if recorder.Code != http.StatusNotImplemented {
		t.Fatalf("PUT status = %d, want 501 (body: %s)", recorder.Code, recorder.Body.String())
	}
	if len(store.rows) != 0 {
		t.Errorf("db written despite missing env mount: %v", store.rows)
	}
}

func TestHandleAppSettingsPutMixedWithoutMountLeavesDBUntouched(t *testing.T) {
	t.Setenv("SETTINGS_ENV_FILE", "")
	store := newFakeSettingsStore()
	useFakeSettingsStore(t, store)

	req := httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"SCRAPING_ENABLED":"true","PUBLIC_HOSTNAME":"x.example.com"}}`))
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)

	if recorder.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", recorder.Code)
	}
	if len(store.rows) != 0 {
		t.Errorf("db written despite file rejection: %v", store.rows)
	}
}

func TestHandleAppSettingsPutSecretWithMount(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	if err := os.WriteFile(path, []byte("TELEGRAM_BOT_TOKEN=old-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SETTINGS_ENV_FILE", path)

	// Masked sentinel leaves the stored secret unchanged.
	req := httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"TELEGRAM_BOT_TOKEN":"***"}}`))
	recorder := httptest.NewRecorder()
	handleAppSettings(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "TELEGRAM_BOT_TOKEN=old-secret") {
		t.Errorf("masked save overwrote secret: %s", raw)
	}

	// A real value updates the mounted env file.
	req = httptest.NewRequest(http.MethodPut, "/api/app-settings",
		strings.NewReader(`{"values":{"TELEGRAM_BOT_TOKEN":"new-secret"}}`))
	recorder = httptest.NewRecorder()
	handleAppSettings(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", recorder.Code, recorder.Body.String())
	}
	raw, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "TELEGRAM_BOT_TOKEN=new-secret") {
		t.Errorf("secret not updated in env file: %s", raw)
	}
}

func TestLoadDBBackedRuntimeConfigUsesEnvForFileBackedKeys(t *testing.T) {
	store := newFakeSettingsStore()
	// Stale DB rows for file-backed cross-service keys must NOT override env.
	store.rows["SNAPSHOT_INTERVAL_MIN"] = appsettings.Setting{Value: "99"}
	store.rows["PUSHPUSH_NOTIFY_SECRET"] = appsettings.Setting{Value: "stale-db-secret", Encrypted: true}
	store.rows["PUSHPUSH_HEARTBEAT_MAX_AGE"] = appsettings.Setting{Value: "99m"}
	store.rows["MM_CEX_CAPABILITY_MAX_AGE"] = appsettings.Setting{Value: "99m"}
	useFakeSettingsStore(t, store)

	t.Setenv("SNAPSHOT_INTERVAL_MIN", "7")
	t.Setenv("PUSHPUSH_NOTIFY_SECRET", "env-sekret")
	t.Setenv("PUSHPUSH_HEARTBEAT_MAX_AGE", "20m")
	t.Setenv("MM_CEX_CAPABILITY_MAX_AGE", "45m")

	oldInterval, oldSecret, oldHeartbeat, oldCap := snapshotIntervalMin, pushpushNotifySecret, pushpushHeartbeatMaxAge, capabilityMaxAge
	defer func() {
		snapshotIntervalMin, pushpushNotifySecret, pushpushHeartbeatMaxAge, capabilityMaxAge =
			oldInterval, oldSecret, oldHeartbeat, oldCap
	}()

	if err := loadDBBackedRuntimeConfig(context.Background()); err != nil {
		t.Fatalf("loadDBBackedRuntimeConfig: %v", err)
	}
	if snapshotIntervalMin != 7 {
		t.Errorf("snapshotIntervalMin = %d, want 7", snapshotIntervalMin)
	}
	if pushpushNotifySecret != "env-sekret" {
		t.Errorf("pushpushNotifySecret = %q, want env-sekret", pushpushNotifySecret)
	}
	if pushpushHeartbeatMaxAge.String() != "20m0s" {
		t.Errorf("pushpushHeartbeatMaxAge = %v", pushpushHeartbeatMaxAge)
	}
	if capabilityMaxAge.String() != "45m0s" {
		t.Errorf("capabilityMaxAge = %v", capabilityMaxAge)
	}
}

func TestSettingsActorUnknownWithoutAuth(t *testing.T) {
	// settingsAuth is only set in main; handlers in tests attribute to unknown.
	req := httptest.NewRequest(http.MethodPut, "/api/app-settings", nil)
	if got := settingsActor(req); got != "unknown" {
		t.Errorf("actor = %q, want unknown", got)
	}
}

func TestHandleAppSettingsReveal(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "real-secret")

	req := httptest.NewRequest(http.MethodPost, "/api/app-settings/reveal",
		strings.NewReader(`{"key":"TELEGRAM_BOT_TOKEN"}`))
	recorder := httptest.NewRecorder()
	handleAppSettingsReveal(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d", recorder.Code)
	}
	decoded := decodeAppSettingsBody(t, recorder.Body.Bytes())
	if decoded["value"] != "real-secret" {
		t.Errorf("value = %v", decoded["value"])
	}

	for name, body := range map[string]string{
		"non-secret": `{"key":"PUBLIC_HOSTNAME"}`,
		"unknown":    `{"key":"NOPE_UNKNOWN"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/app-settings/reveal", strings.NewReader(body))
		recorder := httptest.NewRecorder()
		handleAppSettingsReveal(recorder, req)
		if recorder.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, recorder.Code)
		}
	}
}
