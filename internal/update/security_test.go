package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func writeTarGz(t *testing.T, path string, entries []struct {
	hdr  *tar.Header
	body []byte
}) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	for _, e := range entries {
		if err := tw.WriteHeader(e.hdr); err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractRejectsTarSlipAndHardlinks(t *testing.T) {
	base := t.TempDir()
	dst := filepath.Join(base, "out")

	// 1. Direct traversal entry (../escape.txt).
	p1 := filepath.Join(base, "dotdot.tar.gz")
	writeTarGz(t, p1, []struct {
		hdr  *tar.Header
		body []byte
	}{{
		hdr:  &tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg},
		body: []byte("bad"),
	}})
	if err := Extract(p1, dst); err == nil {
		t.Fatal("expected traversal tar entry to be refused")
	}

	// 2. Hardlink entry refused.
	p2 := filepath.Join(base, "hardlink.tar.gz")
	writeTarGz(t, p2, []struct {
		hdr  *tar.Header
		body []byte
	}{{
		hdr: &tar.Header{Name: "hl", Linkname: "/etc/passwd", Typeflag: tar.TypeLink},
	}})
	if err := Extract(p2, dst); err == nil {
		t.Fatal("expected tar hardlink to be refused")
	}

	// 3. Symlink pointing outside destination (Linux/Unix).
	if runtime.GOOS != "windows" {
		p3 := filepath.Join(base, "symlink.tar.gz")
		writeTarGz(t, p3, []struct {
			hdr  *tar.Header
			body []byte
		}{
			{hdr: &tar.Header{Name: "sub/link", Linkname: "../../outside", Typeflag: tar.TypeSymlink}},
		})
		if err := Extract(p3, dst); err == nil {
			t.Fatal("expected escaping symlink tar entry to be refused")
		}

		// 4. Two-step chained symlink tar-slip (a -> sub, sub/b -> ../.., sub/b/pwned).
		p4 := filepath.Join(base, "chain.tar.gz")
		writeTarGz(t, p4, []struct {
			hdr  *tar.Header
			body []byte
		}{
			{hdr: &tar.Header{Name: "a", Typeflag: tar.TypeDir, Mode: 0o755}},
			{hdr: &tar.Header{Name: "a/link", Linkname: "../..", Typeflag: tar.TypeSymlink}},
			{hdr: &tar.Header{Name: "a/link/pwned", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg}, body: []byte("pwn")},
		})
		if err := Extract(p4, dst); err == nil {
			t.Fatal("expected chained symlink tar-slip to be refused")
		}
		if _, err := os.Stat(filepath.Join(base, "pwned")); err == nil {
			t.Fatal("tar-slip wrote outside destination directory")
		}
	}
}

func TestExtractEnforcesDecompressionCapsAndRejectsZipSymlinks(t *testing.T) {
	oldFile, oldTotal := maxExtractFileBytes, maxExtractTotalBytes
	maxExtractFileBytes, maxExtractTotalBytes = 1024, 1536
	t.Cleanup(func() {
		maxExtractFileBytes, maxExtractTotalBytes = oldFile, oldTotal
	})

	base := t.TempDir()
	zipPath := filepath.Join(base, "bomb.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, err := zw.Create("big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte("A"), 2048)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Extract(zipPath, filepath.Join(base, "out")); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("expected zip bomb size limit refusal, got: %v", err)
	}

	// Zip symlink entry refused.
	symZip := filepath.Join(base, "sym.zip")
	f2, err := os.Create(symZip)
	if err != nil {
		t.Fatal(err)
	}
	zw2 := zip.NewWriter(f2)
	hdr := &zip.FileHeader{Name: "evil"}
	hdr.SetMode(os.ModeSymlink | 0o777)
	sw, err := zw2.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = sw.Write([]byte("/etc/passwd"))
	_ = zw2.Close()
	_ = f2.Close()
	if err := Extract(symZip, filepath.Join(base, "out2")); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected zip symlink refusal, got: %v", err)
	}
}

func TestCombineAttestationsPreservesUnverifiedAsset(t *testing.T) {
	got := combineAttestations("none published", "verified")
	if got == "verified" {
		t.Fatalf("second verified asset masked earlier unattested asset: %q", got)
	}
	if !strings.Contains(got, "partial") || !strings.Contains(got, "none published") {
		t.Fatalf("unexpected combined attestation: %q", got)
	}
	if got := combineAttestations("verified", "verified"); got != "verified" {
		t.Fatalf("all-verified assets should remain verified, got %q", got)
	}
}

func TestChecksumsFailsClosedOnHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream down"))
	}))
	defer srv.Close()

	env := &Env{HTTP: srv.Client()}
	cand := &Candidate{Checksums: &Asset{Name: "checksums.txt", URL: srv.URL}}
	if _, err := env.checksums(context.Background(), cand); err == nil {
		t.Fatal("expected HTTP 500 on checksums asset to fail closed")
	}
}

func TestAcquireLockExcludesConcurrentHolderAndReleasesCleanly(t *testing.T) {
	home := t.TempDir()
	l1, busy, _, err := AcquireLock(home)
	if err != nil || busy || l1 == nil {
		t.Fatalf("first acquire: lock=%v busy=%v err=%v", l1, busy, err)
	}
	l2, busy2, holder, err2 := AcquireLock(home)
	if err2 != nil || !busy2 || l2 != nil {
		t.Fatalf("second acquire while held: lock=%v busy=%v holder=%q err=%v", l2, busy2, holder, err2)
	}
	l1.Release()
	l3, busy3, _, err3 := AcquireLock(home)
	if err3 != nil || busy3 || l3 == nil {
		t.Fatalf("acquire after release: lock=%v busy=%v err=%v", l3, busy3, err3)
	}
	l3.Release()
}

func TestProbeCommandRejectsUnsafeSystemdUnit(t *testing.T) {
	ran := false
	got := probeCommand(context.Background(), "systemctl restart foo;id", func(context.Context, time.Duration, string) (string, error) {
		ran = true
		return "", nil
	})
	if ran {
		t.Fatal("probeCommand must never shell out for systemctl unit with metacharacters")
	}
	if got == "" {
		t.Fatal("expected unsafe systemd unit to be rejected")
	}
}
