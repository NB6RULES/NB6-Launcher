package main

import (
	"archive/zip"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func writeFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// hasher understands the three kinds of checksum the launcher meets: GitHub's "sha256:",
// Google's "sha1:", and "git:" for a file stored in a repo.
func hasher(digest string, size int64) (hash.Hash, string) {
	kind, want, _ := strings.Cut(digest, ":")
	switch kind {
	case "sha256":
		return sha256.New(), want
	case "sha1":
		return sha1.New(), want
	case "git":
		h := sha1.New()
		fmt.Fprintf(h, "blob %d\x00", size)
		return h, want
	}
	return nil, ""
}

func matches(path, digest string) bool {
	st, err := os.Stat(path)
	if err != nil {
		return false
	}
	h, want := hasher(digest, st.Size())
	if h == nil {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = io.Copy(h, f)
	return err == nil && strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want)
}

var downloadHosts = map[string]bool{"github.com": true, "raw.githubusercontent.com": true, "dl.google.com": true}

// download saves url as dest. Nothing appears at dest unless size and checksum are right.
func download(ctx context.Context, c *http.Client, from, dest string, size int64, digest string, progress func(done, total int64)) error {
	if u, err := url.Parse(from); err != nil || !(u.Scheme == "https" && downloadHosts[u.Hostname()] || testMode && u.Hostname() == "127.0.0.1") {
		return errors.New("that download address isn't one this launcher uses")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if free := freeSpace(filepath.Dir(dest)); free >= 0 && free < size+200<<20 {
		return fmt.Errorf("not enough disk space: this needs %s", bytes(size))
	}
	req, err := http.NewRequestWithContext(ctx, "GET", from, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "NB6-Launcher")
	res, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errStopped
		}
		return errors.New("the download could not start. Check the connection")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("the download answered %d", res.StatusCode)
	}
	part := dest + ".part"
	f, err := os.Create(part)
	if err != nil {
		return err
	}
	defer os.Remove(part)
	h, want := hasher(digest, size)
	var w io.Writer = f
	if h != nil {
		w = io.MultiWriter(f, h)
	}
	var done int64
	buf, last := make([]byte, 256<<10), time.Time{}
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				f.Close()
				return err
			}
			done += int64(n)
			if time.Since(last) > 150*time.Millisecond {
				progress(done, size)
				last = time.Now()
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			if ctx.Err() != nil {
				return errStopped
			}
			return errors.New("the download was interrupted")
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if done != size {
		return errors.New("the download is incomplete")
	}
	if h != nil && !strings.EqualFold(hex.EncodeToString(h.Sum(nil)), want) {
		return errors.New("the download doesn't match its published checksum, so it was thrown away")
	}
	return replace(part, dest)
}

var errStopped = errors.New("stopped")

// replace moves from onto to. Windows lets a running program be renamed but not overwritten.
func replace(from, to string) error {
	if _, err := os.Stat(to); err == nil {
		old := to + ".old"
		os.Remove(old)
		if err := os.Rename(to, old); err != nil {
			return errors.New("the old copy is in use. Close the app and try again")
		}
		if err := os.Rename(from, to); err != nil {
			os.Rename(old, to)
			return err
		}
		os.Remove(old) // fails while the old copy runs; the next start clears it
		return nil
	}
	return os.Rename(from, to)
}

// unzip extracts into dir and refuses names that would land outside it.
func unzip(ctx context.Context, from, dir string, progress func(done, total int64)) error {
	z, err := zip.OpenReader(from)
	if err != nil {
		return errors.New("the downloaded zip can't be opened")
	}
	defer z.Close()
	var total, done int64
	for _, f := range z.File {
		total += int64(f.UncompressedSize64)
	}
	if free := freeSpace(dir); free >= 0 && free < total+200<<20 {
		return fmt.Errorf("not enough disk space: unpacking needs %s", bytes(total))
	}
	for _, f := range z.File {
		if ctx.Err() != nil {
			return errStopped
		}
		if !filepath.IsLocal(filepath.FromSlash(f.Name)) || strings.Contains(f.Name, ":") {
			return errors.New("the zip holds an unsafe file name")
		}
		to := filepath.Join(dir, filepath.FromSlash(f.Name))
		if f.FileInfo().IsDir() {
			os.MkdirAll(to, 0o755)
			continue
		}
		if !f.Mode().IsRegular() {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		r, err := f.Open()
		if err != nil {
			return err
		}
		w, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			r.Close()
			return err
		}
		n, err := io.Copy(w, readerCtx{ctx, r})
		r.Close()
		if e := w.Close(); err == nil {
			err = e
		}
		if err != nil {
			if ctx.Err() != nil {
				return errStopped
			}
			return err
		}
		done += n
		progress(done, total)
	}
	return nil
}

type readerCtx struct {
	ctx context.Context
	r   io.Reader
}

func (r readerCtx) Read(p []byte) (int, error) {
	if r.ctx.Err() != nil {
		return 0, r.ctx.Err()
	}
	return r.r.Read(p)
}

func bytes(n int64) string {
	if n >= 1e9 {
		return fmt.Sprintf("%.1f GB", float64(n)/1e9)
	}
	if n >= 1e6 {
		return fmt.Sprintf("%.0f MB", float64(n)/1e6)
	}
	return fmt.Sprintf("%d kB", (n+999)/1000)
}

// findCopy looks for a program the user already has: the launcher's own folder first, then
// Desktop and Downloads. A browser's "App (1).exe" counts too. The newest copy wins.
func findCopy(own, file string, others []string) string {
	if _, err := os.Stat(own); err == nil {
		return own
	}
	ext := filepath.Ext(file)
	re := regexp.MustCompile(`(?i)^` + regexp.QuoteMeta(strings.TrimSuffix(file, ext)) + `(?: \(\d+\))?` + regexp.QuoteMeta(ext) + `$`)
	best, when := "", time.Time{}
	for _, dir := range others {
		list, _ := os.ReadDir(dir)
		for _, d := range list {
			if d.IsDir() || !re.MatchString(d.Name()) {
				continue
			}
			if st, err := d.Info(); err == nil && st.ModTime().After(when) {
				best, when = filepath.Join(dir, d.Name()), st.ModTime()
			}
		}
	}
	return best
}
