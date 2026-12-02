package app

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mtxui/internal/backup"
	"mtxui/internal/store"
)

// The fixtures in testdata/ were made by 1.4.0's code, whose backup keys are X25519: backup-v1.4.0.mtxbackup is a
// backup of a server with the stream live/kept and the stream credential fixture-cam (passphrase backupPass, work
// factor 10); backup-v1.4.0.credential-key is that server's credential key, and backup-v1.4.0.key its backup key
// (the recipient, a newline, the wrapped secret half) as the database held it.

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// payloadKey is the type of key a backup's payload is encrypted to: its age header's stanza, in the clear.
func payloadKey(t *testing.T, data []byte) string {
	t.Helper()
	_, rest, ok := bytes.Cut(data, []byte("-----END AGE ENCRYPTED FILE-----\nage-encryption.org/v1\n-> "))
	if !ok {
		t.Fatal("no payload header")
	}
	typ, _, _ := bytes.Cut(rest, []byte(" "))
	return string(typ)
}

// A backup made by 1.4.0 restores on a fresh server with nothing but its passphrase (D13): the streams, the stream
// credentials and the key they are encrypted with come back. Its X25519 backup key comes back too, so the restored
// server asks for the passphrase to upgrade it.
func TestRestoreA140BackupOnAFreshServer(t *testing.T) {
	ctx := context.Background()
	h, data := backupHarness(t)
	if v := h.backupsView(); v.Configured || v.KeyUpgrade {
		t.Fatalf("fresh: %+v", v)
	}
	file := fixture(t, "backup-v1.4.0.mtxbackup")
	if payloadKey(t, file) != "X25519" {
		t.Fatal("the fixture is not an X25519 backup")
	}
	var up BackupInfo
	rec := h.do("POST", "/api/v1/backups/upload", rawBody(file), contentType("application/octet-stream"))
	h.json(rec, &up)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if rec := h.do("POST", "/api/v1/backups/"+up.Name+"/check", map[string]any{"passphrase": "wrong passphrase"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong passphrase: %d %s", rec.Code, rec.Body)
	}
	var pv RestorePreview
	rec = h.do("POST", "/api/v1/backups/"+up.Name+"/check", map[string]any{"passphrase": backupPass})
	h.json(rec, &pv)
	if rec.Code != http.StatusOK || strings.Join(pv.Database.Streams, ",") != "live/kept" || pv.Database.Credentials < 1 {
		t.Fatalf("check: %d %s", rec.Code, rec.Body)
	}
	h.srv.d.Restart = func() {}
	if rec := h.do("POST", "/api/v1/backups/"+up.Name+"/restore", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body)
	}

	cfg := h.srv.d.Settings
	sr, err := PrepareRestore(cfg, quiet)
	if err != nil || sr == nil {
		t.Fatalf("prepare: %v", err)
	}
	restored, err := store.Open(ctx, filepath.Join(data, "state", "mtxui.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	FinishRestore(ctx, sr, cfg, restored, h.srv.d.Config, h.srv.d.Audit, quiet)
	if key, _ := os.ReadFile(filepath.Join(data, "state", "credential-key")); !bytes.Equal(key, fixture(t, "backup-v1.4.0.credential-key")) {
		t.Error("the credential key is not the backup's")
	}
	creds, _ := restored.ListCredentials(ctx)
	if !slices.ContainsFunc(creds, func(c store.Credential) bool { return c.Name == "fixture-cam" }) {
		t.Errorf("restored credentials: %+v", creds)
	}
	streams, _ := restored.Streams(ctx)
	if len(streams) != 1 || streams[0].Name != "live/kept" {
		t.Errorf("restored streams: %+v", streams)
	}
	if r, ok, _ := restored.Meta(ctx, metaBackupRecipient); !ok || backup.PostQuantum(r) {
		t.Errorf("the restored backup key: %.20s", r)
	}
}

// A server with a 1.4.0 X25519 backup key keeps making backups with it, then moves to a post-quantum key once an
// admin enters the passphrase; backups from before still open.
func TestBackupKeyUpgrade(t *testing.T) {
	h, data := backupHarness(t)
	if rec := h.do("POST", "/api/v1/backups/key-upgrade", map[string]any{"passphrase": backupPass}); rec.Code != http.StatusConflict {
		t.Fatalf("an upgrade without a passphrase: %d", rec.Code)
	}
	recipient, wrapped, _ := strings.Cut(string(fixture(t, "backup-v1.4.0.key")), "\n")
	if err := h.st.SetMetas(context.Background(), map[string]string{metaBackupRecipient: recipient, metaBackupKey: wrapped}); err != nil {
		t.Fatal(err)
	}
	if v := h.backupsView(); !v.Configured || !v.KeyUpgrade {
		t.Fatalf("with a 1.4.0 key: %+v", v)
	}
	backupFile := func() (BackupInfo, []byte) {
		t.Helper()
		var made BackupInfo
		rec := h.do("POST", "/api/v1/backups", nil)
		h.json(rec, &made)
		if rec.Code != http.StatusCreated {
			t.Fatalf("backup: %d %s", rec.Code, rec.Body)
		}
		b, err := os.ReadFile(filepath.Join(data, "backups", made.Name))
		if err != nil {
			t.Fatal(err)
		}
		return made, b
	}
	old, oldFile := backupFile()
	if payloadKey(t, oldFile) != "X25519" {
		t.Fatalf("before the upgrade: %s", payloadKey(t, oldFile))
	}
	// Backups are named by the second: the next one gets this one's name otherwise.
	oldName := "mtxui-20261201-033000-scheduled.mtxbackup"
	if err := os.Rename(filepath.Join(data, "backups", old.Name), filepath.Join(data, "backups", oldName)); err != nil {
		t.Fatal(err)
	}

	rec := h.do("POST", "/api/v1/backups/key-upgrade", map[string]any{"passphrase": "not the passphrase"})
	if rec.Code != http.StatusUnauthorized || decode(rec)["error"] != "passphrase" {
		t.Fatalf("a wrong passphrase: %d %s", rec.Code, rec.Body)
	}
	if action, _, details := lastAudit(t, h); action != "backup.key-upgrade" || details["error"] == nil {
		t.Errorf("audit of the refused upgrade: %s %v", action, details)
	}
	if !h.backupsView().KeyUpgrade {
		t.Fatal("a wrong passphrase upgraded the key")
	}
	if rec := h.do("POST", "/api/v1/backups/key-upgrade", map[string]any{"passphrase": backupPass}); rec.Code != http.StatusNoContent {
		t.Fatalf("upgrade: %d %s", rec.Code, rec.Body)
	}
	if action, _, details := lastAudit(t, h); action != "backup.key-upgrade" || details["key"] != "post-quantum" {
		t.Errorf("audit of the upgrade: %s %v", action, details)
	}
	if v := h.backupsView(); !v.Configured || v.KeyUpgrade {
		t.Fatalf("after the upgrade: %+v", v)
	}
	if rec := h.do("POST", "/api/v1/backups/key-upgrade", map[string]any{"passphrase": backupPass}); rec.Code != http.StatusNoContent {
		t.Fatalf("a second upgrade: %d", rec.Code)
	}
	_, newFile := backupFile()
	if payloadKey(t, newFile) != "mlkem768x25519" {
		t.Fatalf("after the upgrade: %s", payloadKey(t, newFile))
	}

	// Both open with the same passphrase.
	if rec := h.do("POST", "/api/v1/backups/"+oldName+"/check", map[string]any{"passphrase": backupPass}); rec.Code != http.StatusOK {
		t.Fatalf("check the backup from before: %d %s", rec.Code, rec.Body)
	}
	rd, err := backup.Open(bytes.NewReader(newFile))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rd.Extract(backupPass, t.TempDir(), backup.Limits{DB: 1 << 30, Total: 1 << 30}); err != nil {
		t.Fatalf("the new backup: %v", err)
	}
}
