package update

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/dmmdea/offload-harness/internal/winexec"
)

// Download streams asset into dir, hashing as it goes, and verifies size and the publisher's sha256 digest. The file
// is removed on any mismatch. It returns the path and the verified size.
func Download(ctx context.Context, hc *http.Client, a Asset, dir string, logf func(string, ...any)) (string, int64, error) {
	if !strings.HasPrefix(a.Digest, "sha256:") {
		return "", 0, fmt.Errorf("%s: the publisher gave no sha256 digest (%q); refusing to install unverified bytes", a.Name, truncate(a.Digest, 20))
	}
	want := strings.ToLower(strings.TrimPrefix(a.Digest, "sha256:"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", "local-offload-update")
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("download %s: HTTP %d", a.Name, resp.StatusCode)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", 0, err
	}
	if a.Name == "" || a.Name == "." || a.Name == ".." || strings.ContainsAny(a.Name, `/\:`+"\x00") || filepath.Base(a.Name) != a.Name {
		return "", 0, fmt.Errorf("invalid asset name %q", a.Name)
	}
	path := filepath.Join(dir, a.Name)
	f, err := os.Create(path)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	pr := &progress{r: resp.Body, total: a.Size, name: a.Name, logf: logf}
	n, err := io.Copy(io.MultiWriter(f, h), pr)
	cerr := f.Close()
	if err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
		return "", 0, fmt.Errorf("download %s: %w", a.Name, err)
	}
	if a.Size > 0 && n != a.Size {
		_ = os.Remove(path)
		return "", 0, fmt.Errorf("%s: downloaded %d bytes, the publisher lists %d", a.Name, n, a.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		_ = os.Remove(path)
		return "", 0, fmt.Errorf("%s: sha256 %s does not match the publisher's digest %s; the file was discarded", a.Name, got, want)
	}
	return path, n, nil
}

type progress struct {
	r     io.Reader
	total int64
	read  int64
	next  int64
	name  string
	logf  func(string, ...any)
}

func (p *progress) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.read += int64(n)
	if p.logf != nil && p.total > 32<<20 && p.read >= p.next {
		p.logf("  downloading %s: %d of %d MiB", p.name, p.read>>20, p.total>>20)
		p.next = p.read + p.total/4
	}
	return n, err
}

// Attest runs `gh attestation verify` on a downloaded file when gh is on PATH. A publisher with no attestation
// published is recorded as "none published"; anything else that fails is a failure (fail closed).
func Attest(ctx context.Context, repo, file string) (string, error) {
	gh, err := exec.LookPath("gh")
	if err != nil || repo == "" || strings.HasPrefix(repo, "npm:") {
		return "skipped (gh not available)", nil
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	out, err := winexec.CommandContext(cctx, gh, "attestation", "verify", file, "--repo", repo).CombinedOutput()
	if err == nil {
		return "verified", nil
	}
	low := strings.ToLower(string(out))
	switch {
	// Only the two answers that mean "this publisher attests nothing here": a bare "not found" also matches failures
	// of the check itself ("trusted root not found"), which must not pass as "none published".
	case strings.Contains(low, "no attestations found"), strings.Contains(low, "http 404"):
		return "none published", nil // the publisher does not attest this repository's releases
	case strings.Contains(low, "gh auth login"), strings.Contains(low, "authentication token"), strings.Contains(low, "http 401"):
		return "skipped (gh is not signed in)", nil
	}
	return "", fmt.Errorf("gh attestation verify failed: %s", truncate(strings.TrimSpace(string(out)), 300))
}

// Archive extraction bounds prevent zip/tar decompression bombs from exhausting disk.
// Vars rather than consts so unit tests can exercise the cap cheaply.
var (
	maxExtractFileBytes  int64 = 2 << 30 // 2 GiB per extracted file (CUDA runtime libraries can exceed 1 GiB)
	maxExtractTotalBytes int64 = 4 << 30 // 4 GiB total extracted bytes per archive
	maxExtractEntries          = 50000
)

// Extract unpacks a .zip or .tar.gz into dir. Entries that would leave dir,
// symlink outside dir, or exceed decompression bounds are refused.
func Extract(archive, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	switch {
	case strings.HasSuffix(archive, ".zip"):
		return extractZip(archive, dir)
	case strings.HasSuffix(archive, ".tar.gz"), strings.HasSuffix(archive, ".tgz"):
		return extractTarGz(archive, dir)
	}
	return fmt.Errorf("%s: not a .zip or .tar.gz", filepath.Base(archive))
}

func safeRelEntry(name string) (string, error) {
	if strings.ContainsRune(name, 0) {
		return "", fmt.Errorf("archive entry %q contains NUL byte", name)
	}
	clean := filepath.Clean(filepath.FromSlash(name))
	if clean == "." || clean == "" {
		return ".", nil
	}
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q leaves the destination", name)
	}
	return clean, nil
}

func copyBounded(dst io.Writer, src io.Reader, entry string, total *int64) error {
	remainTotal := maxExtractTotalBytes - *total
	if remainTotal < 0 {
		remainTotal = 0
	}
	capBytes := maxExtractFileBytes
	if remainTotal < capBytes {
		capBytes = remainTotal
	}
	n, err := io.Copy(dst, io.LimitReader(src, capBytes+1))
	if err != nil {
		return err
	}
	if n > capBytes {
		return fmt.Errorf("archive entry %q exceeds extraction size limit", entry)
	}
	*total += n
	return nil
}

func extractZip(archive, dir string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var totalBytes int64
	if len(zr.File) > maxExtractEntries {
		return fmt.Errorf("zip archive has %d entries (limit %d)", len(zr.File), maxExtractEntries)
	}
	for _, f := range zr.File {
		rel, err := safeRelEntry(f.Name)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}
		if f.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("zip archive symlink entry %q refused", f.Name)
		}
		if f.FileInfo().IsDir() {
			if err := root.MkdirAll(rel, 0o755); err != nil {
				return err
			}
			continue
		}
		if parent := filepath.Dir(rel); parent != "." {
			if err := root.MkdirAll(parent, 0o755); err != nil {
				return err
			}
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := (f.Mode().Perm() & 0o755) | 0o644
		out, err := root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			rc.Close()
			return err
		}
		cerr := copyBounded(out, rc, f.Name, &totalBytes)
		rc.Close()
		if e := out.Close(); cerr == nil {
			cerr = e
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}

func extractTarGz(archive, dir string) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		realDir = absDir
	}
	root, err := os.OpenRoot(absDir)
	if err != nil {
		return err
	}
	defer root.Close()

	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var totalBytes int64
	entries := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		entries++
		if entries > maxExtractEntries {
			return fmt.Errorf("tar archive exceeds %d entry limit", maxExtractEntries)
		}
		rel, err := safeRelEntry(h.Name)
		if err != nil {
			return err
		}
		if rel == "." {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(rel, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if parent := filepath.Dir(rel); parent != "." {
				if err := root.MkdirAll(parent, 0o755); err != nil {
					return err
				}
			}
			// os.Root refuses opening through any symlink pointing outside dir,
			// closing tar-slip attacks even if an earlier entry created a symlink.
			if info, lerr := root.Lstat(rel); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("archive entry %q collides with symlink", h.Name)
			}
			mode := (os.FileMode(h.Mode) & 0o755) | 0o644
			out, err := root.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			cerr := copyBounded(out, tr, h.Name, &totalBytes)
			if e := out.Close(); cerr == nil {
				cerr = e
			}
			if cerr != nil {
				return cerr
			}
		case tar.TypeSymlink:
			if runtime.GOOS == "windows" {
				continue
			}
			target := h.Linkname
			if target == "" || strings.ContainsRune(target, 0) || filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
				return fmt.Errorf("archive link %q points outside the destination", h.Name)
			}
			if parent := filepath.Dir(rel); parent != "." {
				if err := root.MkdirAll(parent, 0o755); err != nil {
					return err
				}
				// Ensure parent chain resolves inside realDir (cannot chain through a symlink).
				realParent, perr := filepath.EvalSymlinks(filepath.Join(absDir, parent))
				if perr != nil {
					return fmt.Errorf("archive link %q parent cannot be verified: %w", h.Name, perr)
				}
				if pr, rerr := filepath.Rel(realDir, realParent); rerr != nil || pr == ".." || strings.HasPrefix(pr, ".."+string(filepath.Separator)) {
					return fmt.Errorf("archive link %q escapes destination via parent symlink", h.Name)
				}
			}
			dst := filepath.Join(realDir, rel)
			resolved := filepath.Clean(filepath.Join(filepath.Dir(dst), filepath.FromSlash(target)))
			if r, rerr := filepath.Rel(realDir, resolved); rerr != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
				return fmt.Errorf("archive link %q points outside the destination", h.Name)
			}
			_ = root.Remove(rel)
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
		case tar.TypeLink:
			return fmt.Errorf("archive hardlink entry %q refused", h.Name)
		}
	}
}

// hoistSingleDir lifts the contents of dir's only subdirectory into dir when dir holds nothing else (the
// "llama-<tag>/" wrapper some archives carry), so the live path is the directory that holds the binaries.
func hoistSingleDir(dir string) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	if len(ents) != 1 || !ents[0].IsDir() {
		return nil
	}
	inner := filepath.Join(dir, ents[0].Name())
	sub, err := os.ReadDir(inner)
	if err != nil {
		return err
	}
	tmp := inner + ".hoist"
	if err := os.Rename(inner, tmp); err != nil {
		return err
	}
	for _, e := range sub {
		if err := os.Rename(filepath.Join(tmp, e.Name()), filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return os.Remove(tmp)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// findFile returns the first file called name under dir.
func findFile(dir, name string) string {
	var found string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if !d.IsDir() && strings.EqualFold(d.Name(), name) {
			found = p
		}
		return nil
	})
	return found
}
