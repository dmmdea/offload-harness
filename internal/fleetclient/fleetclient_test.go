package fleetclient

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCleanMediaNameAndMediaURL(t *testing.T) {
	good := []struct {
		in   string
		want string
		esc  string
	}{
		{"clip.mp4", "clip.mp4", "/fleet/media/clip.mp4"},
		{"/srv/media/out 1.mp4", "out 1.mp4", "/fleet/media/out%201.mp4"},
		{`D:\media\a#b.segments.json`, "a#b.segments.json", "/fleet/media/a%23b.segments.json"},
	}
	for _, tc := range good {
		got, err := CleanMediaName(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("CleanMediaName(%q) = %q, %v; want %q, nil", tc.in, got, err, tc.want)
		}
		u, err := MediaURL("http://127.0.0.1:18811/", tc.in)
		if err != nil || !strings.HasSuffix(u, tc.esc) {
			t.Fatalf("MediaURL(%q) = %q, %v; want suffix %q", tc.in, u, err, tc.esc)
		}
	}
	for _, bad := range []string{"", ".", "..", "/", "/dir/", `C:\dir\`, "foo:bar", "a\x00b", "../.."} {
		if got, err := CleanMediaName(bad); err == nil {
			t.Errorf("CleanMediaName(%q) = %q, want error", bad, got)
		}
	}
}

func TestDownloadFileEnforcesCapAndUsesUniquePartFiles(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-1" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dir := t.TempDir()
	// Oversized download is rejected and leaves no destination or stray .part file.
	over := filepath.Join(dir, "over.bin")
	if err := DownloadFile(context.Background(), srv.Client(), "tok-1", srv.URL, "over.bin", over, 512); err == nil {
		t.Fatal("oversized download succeeded, want error")
	}
	if _, err := os.Stat(over); !os.IsNotExist(err) {
		t.Fatalf("oversized download created %s", over)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("stray temp files left after rejected download: %v", entries)
	}

	// Concurrent downloads to the same target use unique .part files and leave a clean result.
	dst := filepath.Join(dir, "clip.mp4")
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- DownloadFile(context.Background(), srv.Client(), "tok-1", srv.URL, "clip.mp4", dst, 4096)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent download failed: %v", err)
		}
	}
	got, err := os.ReadFile(dst)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded file mismatch: err=%v len=%d", err, len(got))
	}
}

func TestTruncateBodyPreservesUTF8(t *testing.T) {
	// 3-byte UTF-8 rune right on the cut boundary must not produce invalid UTF-8.
	in := []byte("abc\xe2\x80\xa6def")
	got := TruncateBody(in, 4)
	if got != "abc…" {
		t.Fatalf("TruncateBody = %q, want %q", got, "abc…")
	}
}
