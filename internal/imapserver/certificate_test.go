package imapserver

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCertificateReload(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
		writeCertificate(t, certFile, keyFile, 1)
		logs := &syncBuffer{}
		served, err := loadCertificate(certFile, keyFile, slog.New(slog.NewJSONHandler(logs, nil)))
		if err != nil {
			t.Fatalf("loadCertificate() error = %v", err)
		}
		want := func(serial int64) {
			t.Helper()
			current, err := served.get(nil)
			if err != nil {
				t.Fatalf("get() error = %v", err)
			}
			if got := current.Leaf.SerialNumber.Int64(); got != serial {
				t.Errorf("serial number = %d, want %d", got, serial)
			}
		}
		// The files are written on the real clock, faster than some disks can
		// tell apart.
		renew := func(serial int64) {
			t.Helper()
			writeCertificate(t, certFile, keyFile, serial)
			changed := time.Date(2026, 1, int(serial), 0, 0, 0, 0, time.UTC)
			for _, file := range []string{certFile, keyFile} {
				if err := os.Chtimes(file, changed, changed); err != nil {
					t.Fatalf("change time: %v", err)
				}
			}
		}
		renew(2)
		want(1) // Looked at less than a minute ago.
		time.Sleep(certificateCheckInterval)
		want(2)
		time.Sleep(certificateCheckInterval)
		want(2)
		if got := strings.Count(logs.String(), "imap certificate loaded"); got != 2 {
			t.Errorf("loaded %d times, want 2", got)
		}

		// A renewal that is half done, then one that is gone.
		half, err := os.ReadFile(certFile)
		if err != nil {
			t.Fatalf("read certificate: %v", err)
		}
		renew(3)
		complete, err := os.ReadFile(certFile)
		if err != nil {
			t.Fatalf("read certificate: %v", err)
		}
		os.WriteFile(certFile, half, 0o600)
		time.Sleep(certificateCheckInterval)
		want(2)
		// Tried again although nothing changed: it may have been a permission.
		time.Sleep(certificateCheckInterval)
		want(2)
		os.Remove(certFile)
		time.Sleep(certificateCheckInterval)
		want(2)
		if got := strings.Count(logs.String(), `"level":"ERROR"`); got != 3 {
			t.Errorf("%d errors logged, want 3: %s", got, logs)
		}
		if strings.Contains(logs.String(), "PRIVATE KEY") {
			t.Errorf("the log contains the key: %s", logs)
		}
		os.WriteFile(certFile, complete, 0o600)
		time.Sleep(certificateCheckInterval)
		want(3)

		// Only the time of the key is different.
		os.Chtimes(keyFile, time.Time{}, time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
		time.Sleep(certificateCheckInterval)
		want(3)
		if got := strings.Count(logs.String(), "imap certificate loaded"); got != 4 {
			t.Errorf("loaded %d times, want 4", got)
		}
	})
}

func TestLoadCertificateRefusesBadFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	otherCert, otherKey := filepath.Join(dir, "other.pem"), filepath.Join(dir, "other.key")
	writeCertificate(t, certFile, keyFile, 1)
	writeCertificate(t, otherCert, otherKey, 2)
	missing := filepath.Join(dir, "missing.pem")
	for name, files := range map[string][2]string{
		"no certificate":            {missing, keyFile},
		"no key":                    {certFile, missing},
		"key of another":            {certFile, otherKey},
		"files the wrong way round": {keyFile, certFile},
	} {
		if _, err := loadCertificate(files[0], files[1], slog.New(slog.DiscardHandler)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
