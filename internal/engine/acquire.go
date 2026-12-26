package engine

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jdinthe/zimsync/internal/catalog"
)

// ErrUnknownArchive is returned by Acquire for a name no list entry covers.
var ErrUnknownArchive = errors.New("no such archive")

// Acquire downloads archives, smallest first. With no names it takes those that are due or
// missing; named archives are downloaded whenever a newer release exists, whatever their
// max-age. It uses the last check's results, so run Check first.
func (e *Engine) Acquire(ctx context.Context, names []string) error {
	e.setBusy("acquiring")
	defer e.setBusy("")

	todo, err := e.pick(names)
	if err != nil {
		return err
	}
	if len(todo) == 0 {
		e.log.Info("nothing to download")
		return nil
	}

	// Sizes first, so the small ones aren't stuck behind a 100 GB download.
	for i := range todo {
		if todo[i].Size == 0 {
			if n, err := e.size(ctx, todo[i]); err == nil {
				todo[i].Size = n
				e.update(todo[i].Base, func(a *Archive, h *history) { a.Size, h.Size, h.SizeFile = n, n, a.Latest })
			}
		}
	}
	sort.SliceStable(todo, func(i, j int) bool { return todo[i].Size < todo[j].Size })

	var failed []string
	for _, a := range todo {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := e.acquireOne(ctx, a); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.log.Error("download failed", "file", a.Latest, "err", err)
			failed = append(failed, a.Base)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d downloads failed: %s", len(failed), len(todo), strings.Join(failed, ", "))
	}
	return nil
}

func (e *Engine) pick(names []string) ([]Archive, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var todo []Archive
	if len(names) == 0 {
		for _, a := range e.archives {
			if a.State == StateDue || a.State == StateMissing {
				todo = append(todo, a)
			}
		}
		return todo, nil
	}
	byBase := map[string]Archive{}
	for _, a := range e.archives {
		byBase[a.Base] = a
	}
	for _, n := range names {
		a, ok := byBase[n]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknownArchive, n)
		}
		if a.Latest != "" && a.Latest != a.Local && (a.Local == "" || catalog.Newer(a.LatestRelease, a.LocalRelease)) {
			todo = append(todo, a)
		}
	}
	return todo, nil
}

// update changes one archive's status and history under the lock, and saves.
func (e *Engine) update(base string, f func(*Archive, *history)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.history[base]
	var a *Archive
	for i := range e.archives {
		if e.archives[i].Base == base {
			a = &e.archives[i]
			break
		}
	}
	if a == nil {
		a = &Archive{}
	}
	f(a, &h)
	e.history[base] = h
	e.save()
}

func (e *Engine) url(a Archive) string { return e.cfg.BaseURL + "/" + a.Dir + "/" + a.Latest }

func (e *Engine) size(ctx context.Context, a Archive) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, e.url(a), nil)
	if err != nil {
		return 0, err
	}
	resp, err := e.cfg.Client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength < 0 {
		return 0, fmt.Errorf("HEAD %s: %s", req.URL, resp.Status)
	}
	return resp.ContentLength, nil
}

func (e *Engine) acquireOne(ctx context.Context, a Archive) (err error) {
	dst := filepath.Join(e.cfg.Dir, a.Latest)
	part := dst + ".part"
	defer func() {
		now := e.cfg.Now()
		e.mu.Lock()
		e.download = nil
		e.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			e.update(a.Base, func(x *Archive, h *history) {
				x.Error, x.ErrorAt, h.Error, h.ErrorAt = err.Error(), &now, err.Error(), &now
				x.State = e.stateWithout(*x)
			})
		} else if ctx.Err() != nil {
			e.update(a.Base, func(x *Archive, h *history) { x.State = e.stateWithout(*x) })
		}
	}()

	var have int64
	if fi, err := os.Stat(part); err == nil {
		have = fi.Size()
	}
	if a.Size > 0 {
		free, _, err := diskSpace(e.cfg.Dir)
		if err == nil && free-(a.Size-have) < e.cfg.Reserve {
			return fmt.Errorf("not enough space for %s: needs %s more, %s free, keeping %s spare",
				a.Latest, catalog.FormatSize(a.Size-have), catalog.FormatSize(free), catalog.FormatSize(e.cfg.Reserve))
		}
	}

	e.log.Info("downloading", "file", a.Latest, "size", catalog.FormatSize(a.Size), "resume_from", have)
	e.mu.Lock()
	e.download = &Progress{File: a.Latest, Bytes: have, Total: a.Size, Started: e.cfg.Now(), startBytes: have}
	e.mu.Unlock()
	e.update(a.Base, func(x *Archive, _ *history) { x.State = StateDownloading })

	if err := e.fetch(ctx, e.url(a), part); err != nil {
		return err
	}
	if err := e.verify(ctx, a, part); err != nil {
		return err
	}
	if err := os.Rename(part, dst); err != nil {
		return err
	}

	// The new release is in place: remove older releases and stale partial downloads.
	old, _ := filepath.Glob(filepath.Join(e.cfg.Dir, a.Base+"_*"))
	for _, p := range old {
		name := filepath.Base(p)
		f := strings.TrimSuffix(name, ".part")
		if b, _, ok := catalog.ParseFile(f); !ok || b != a.Base || name == a.Latest {
			continue
		}
		e.log.Info("removing old release", "file", name)
		if err := os.Remove(p); err != nil {
			e.log.Warn("removing old release", "file", name, "err", err)
		}
	}

	now := e.cfg.Now()
	e.update(a.Base, func(x *Archive, h *history) {
		x.Local, x.LocalRelease, x.State = a.Latest, a.LatestRelease, StateCurrent
		x.LastAcquired, x.Error, x.ErrorAt = &now, "", nil
		h.LastAcquired, h.Error, h.ErrorAt = &now, "", nil
	})
	e.log.Info("downloaded", "file", a.Latest)
	if err := e.RebuildLibrary(ctx); err != nil {
		e.log.Error("updating library", "err", err)
	}
	return nil
}

// stateWithout is an archive's state when it isn't (any longer) downloading.
func (e *Engine) stateWithout(a Archive) string {
	switch {
	case a.Latest == "":
		return StateUnavailable
	case a.Local == "":
		return StateMissing
	case !catalog.Newer(a.LatestRelease, a.LocalRelease):
		return StateCurrent
	case a.maxAge.Due(a.LocalRelease, e.cfg.Now()):
		return StateDue
	default:
		return StateOutdated
	}
}

// fetch downloads url into part, resuming what's there and retrying with a growing wait.
func (e *Engine) fetch(ctx context.Context, url, part string) error {
	wait := e.cfg.RetryWait
	var err error
	for attempt := 1; attempt <= e.cfg.Retries; attempt++ {
		err = e.fetchOnce(ctx, url, part)
		var perm permanentError
		if err == nil || ctx.Err() != nil || errors.As(err, &perm) {
			return err
		}
		if attempt < e.cfg.Retries {
			e.log.Warn("download interrupted, retrying", "url", url, "attempt", attempt, "wait", wait, "err", err)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
			wait *= 2
		}
	}
	return err
}

type permanentError struct{ error }

func (e *Engine) fetchOnce(ctx context.Context, url, part string) error {
	f, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return permanentError{err}
	}
	defer f.Close()
	off, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return permanentError{err}
	}
	if off > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(off, 10)+"-")
	}
	resp, err := e.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	var total int64 = -1
	switch resp.StatusCode {
	case http.StatusPartialContent:
		start, size, ok := contentRange(resp.Header.Get("Content-Range"))
		if !ok || start != off {
			// Not the range we asked for: start over.
			if err := f.Truncate(0); err != nil {
				return err
			}
			return fmt.Errorf("server sent an unexpected range (%q); restarting", resp.Header.Get("Content-Range"))
		}
		total = size
	case http.StatusOK:
		// Server ignored the range (or there was nothing to resume): start from the top.
		if off > 0 {
			e.log.Info("server can't resume; downloading from the start", "url", url)
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		off = 0
		total = resp.ContentLength
	case http.StatusRequestedRangeNotSatisfiable:
		if _, size, ok := contentRange(resp.Header.Get("Content-Range")); ok && size == off {
			return nil // already complete
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
		return errors.New("partial file is larger than the download; restarting")
	case http.StatusNotFound, http.StatusGone, http.StatusForbidden:
		return permanentError{fmt.Errorf("GET %s: %s", url, resp.Status)}
	default:
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}

	e.mu.Lock()
	if e.download != nil {
		e.download.Bytes, e.download.Total = off, max(total, e.download.Total)
	}
	e.mu.Unlock()

	// Give up on a connection that goes quiet: the retry resumes on a fresh one.
	stall := time.AfterFunc(e.cfg.StallAfter, func() { cancel(errStalled) })
	defer stall.Stop()
	w := bufio.NewWriterSize(f, 1<<20)
	buf := make([]byte, 256<<10)
	n := off
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			stall.Reset(e.cfg.StallAfter)
			if _, err := w.Write(buf[:k]); err != nil {
				return permanentError{err}
			}
			n += int64(k)
			e.mu.Lock()
			if e.download != nil {
				e.download.Bytes = n
			}
			e.mu.Unlock()
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			w.Flush()
			if c := context.Cause(ctx); errors.Is(c, errStalled) {
				return c
			}
			return rerr
		}
	}
	if err := w.Flush(); err != nil {
		return permanentError{err}
	}
	if err := f.Close(); err != nil {
		return permanentError{err}
	}
	if total >= 0 && n != total {
		return fmt.Errorf("connection closed at %d of %d bytes", n, total)
	}
	return nil
}

var errStalled = errors.New("no data received for a while")

// contentRange parses "bytes 100-199/1000" and "bytes */1000".
func contentRange(h string) (start, size int64, ok bool) {
	h, found := strings.CutPrefix(h, "bytes ")
	if !found {
		return 0, 0, false
	}
	rng, sz, found := strings.Cut(h, "/")
	if !found {
		return 0, 0, false
	}
	size, err := strconv.ParseInt(sz, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if rng == "*" {
		return 0, size, true
	}
	s, _, _ := strings.Cut(rng, "-")
	start, err = strconv.ParseInt(s, 10, 64)
	return start, size, err == nil
}

// verify checks part against the server's published SHA-256, when there is one. On a
// mismatch the partial file is deleted, so the next attempt starts fresh.
func (e *Engine) verify(ctx context.Context, a Archive, part string) error {
	want, err := e.checksum(ctx, e.url(a)+".sha256")
	if err != nil {
		e.log.Warn("no checksum to verify against", "file", a.Latest, "err", err)
		return nil
	}
	f, err := os.Open(part)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(part)
		return fmt.Errorf("checksum mismatch for %s (got %s, want %s); deleted the download", a.Latest, got, want)
	}
	e.log.Info("checksum ok", "file", a.Latest)
	return nil
}

func (e *Engine) checksum(ctx context.Context, url string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := e.cfg.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	sum, _, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	if len(sum) != 64 {
		return "", fmt.Errorf("GET %s: not a SHA-256 checksum", url)
	}
	return strings.ToLower(sum), nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
