// Package fleetclient consolidates the shared HTTP, bearer-auth, bounded JSON,
// media-URL validation, and atomic file-download primitives used across the
// remote fleet lane callers (accelremote, composeremote, forecastremote,
// mediaremote, sttremote, textremote, visionremote).
//
// Keeping one transport constructor, one path-validation/escaping rule for
// /fleet/media/<name>, and one bounded atomic downloader closes per-package
// security and reliability drift (such as unbounded io.Copy, deterministic
// .part collisions, or unescaped media paths).
package fleetclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dmmdea/offload-harness/internal/netguard"
	"github.com/dmmdea/offload-harness/internal/rosterprobe"
)

// DefaultMaxDownloadBytes caps single-artifact downloads from /fleet/media/ when
// a caller passes maxBytes <= 0 (2 GiB — comfortably above rendered video files
// while still preventing unbounded disk exhaustion from a misbehaving peer).
const DefaultMaxDownloadBytes int64 = 2 << 30

// NewHTTPClient builds a tailnet/loopback-only fleet HTTP client that refuses
// redirects and shares the process-wide netguard.SafeTransport pool. A zero
// timeout leaves per-request deadlines to each call's context.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     netguard.SafeTransport(nil),
		Timeout:       timeout,
		CheckRedirect: rosterprobe.NoRedirect,
	}
}

// ApplyAuth attaches the fleet bearer header when token is non-empty.
func ApplyAuth(token string, req *http.Request) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// TruncateBody trims b and bounds it to at most maxBytes bytes on a valid UTF-8
// rune boundary, appending an ellipsis when clipped.
func TruncateBody(b []byte, maxBytes int) string {
	s := strings.TrimSpace(string(b))
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := s[:maxBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

// GetJSON issues an authenticated GET to rawURL, reads up to maxBody bytes,
// requires HTTP 200, and decodes the JSON body into T.
func GetJSON[T any](ctx context.Context, client *http.Client, token, rawURL string, maxBody int64) (T, error) {
	var zero T
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return zero, err
	}
	ApplyAuth(token, req)
	resp, err := client.Do(req)
	if err != nil {
		return zero, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return zero, err
	}
	if resp.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("GET %s: status %d: %s", rawURL, resp.StatusCode, TruncateBody(body, 256))
	}
	var v T
	if err := json.Unmarshal(body, &v); err != nil {
		return zero, fmt.Errorf("GET %s: not JSON: %w", rawURL, err)
	}
	return v, nil
}

// CleanMediaName extracts and validates a bare filename from a remote path
// (whichever OS separator wrote it). It rejects empty names, ".", "..", path
// separators, drive/NTFS stream colons, and NUL bytes so the returned name is
// safe for both /fleet/media/<escaped> URLs and local directory joins.
func CleanMediaName(p string) (string, error) {
	raw := strings.TrimSpace(p)
	if raw == "" {
		return "", fmt.Errorf("the node named an empty output file name")
	}
	slash := strings.ReplaceAll(raw, `\`, "/")
	if strings.HasSuffix(slash, "/") {
		return "", fmt.Errorf("the node named an output %q that is not a plain file name", p)
	}
	n := path.Base(slash)
	if n == "" || n == "." || n == ".." || n == "/" || strings.ContainsAny(n, ":/\\\x00") {
		return "", fmt.Errorf("the node named an output %q that is not a plain file name", p)
	}
	return n, nil
}

// MediaURL validates name via CleanMediaName and returns
// "<base>/fleet/media/<url.PathEscape(clean)>".
func MediaURL(base, name string) (string, error) {
	clean, err := CleanMediaName(name)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(base, "/") + "/fleet/media/" + url.PathEscape(clean), nil
}

// DownloadFile streams an authenticated GET response from rawURL into a unique
// temporary file beside dst, enforces maxBytes (defaulting to
// DefaultMaxDownloadBytes when <= 0), and atomically renames it into place.
// Any error removes the temporary file and leaves dst untouched.
func DownloadFile(ctx context.Context, client *http.Client, token, rawURL, label, dst string, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDownloadBytes
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	ApplyAuth(token, req)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("GET %s: %w", label, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("GET %s: status %d: %s", label, resp.StatusCode, TruncateBody(b, 300))
	}
	if resp.ContentLength > maxBytes {
		return fmt.Errorf("GET %s: response size %d bytes exceeds limit %d", label, resp.ContentLength, maxBytes)
	}
	dir := filepath.Dir(dst)
	f, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".*.part")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		cleanup()
		return fmt.Errorf("GET %s: %w", label, err)
	}
	if n > maxBytes {
		cleanup()
		return fmt.Errorf("GET %s: download exceeded limit of %d bytes", label, maxBytes)
	}
	_ = f.Chmod(0o644)
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	var renameErr error
	for attempt := 0; attempt < 5; attempt++ {
		renameErr = os.Rename(tmp, dst)
		if renameErr == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	_ = os.Remove(tmp)
	return renameErr
}
