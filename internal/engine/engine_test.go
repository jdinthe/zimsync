package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jdinthe/zimsync/internal/catalog"
)

// fakeKiwix serves a directory listing, files, and their .sha256 files.
type fakeKiwix struct {
	files      map[string][]byte // "dir/file" -> content
	badSum     map[string]bool   // publish a wrong checksum
	noRange    bool              // ignore Range headers
	cutOnce    atomic.Int32      // cut the next N GETs halfway through
	gets       atomic.Int32
	rangesSeen []string
}

func (f *fakeKiwix) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Like dumps.wikimedia.org, a Kiwix mirror: Go's default User-Agent is refused.
	if strings.HasPrefix(r.UserAgent(), "Go-http-client") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/zim/")
	if dir, ok := strings.CutSuffix(p, "/"); ok {
		for k := range f.files {
			if d, file, _ := strings.Cut(k, "/"); d == dir {
				fmt.Fprintf(w, "<a href=\"%s\">%s</a>\n<a href=\"%s.sha256\">x</a>\n", file, file, file)
			}
		}
		return
	}
	if k, ok := strings.CutSuffix(p, ".sha256"); ok {
		b, found := f.files[k]
		if !found {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(b)
		if f.badSum[k] {
			sum[0] ^= 0xff
		}
		fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), filepath.Base(k))
		return
	}
	b, ok := f.files[p]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		return
	}
	f.gets.Add(1)
	start := 0
	if rg := r.Header.Get("Range"); rg != "" && !f.noRange {
		f.rangesSeen = append(f.rangesSeen, rg)
		start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
		if start >= len(b) {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(b)))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(b)-1, len(b)))
		w.Header().Set("Content-Length", strconv.Itoa(len(b)-start))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	}
	body := b[start:]
	if f.cutOnce.Load() > 0 {
		f.cutOnce.Add(-1)
		w.Write(body[:len(body)/2])
		// Hijack and close: the client sees a short body.
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			conn.Close()
		}
		return
	}
	w.Write(body)
}

func blob(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i) ^ seed
	}
	return b
}

func setup(t *testing.T, list string, fk *fakeKiwix) (*Engine, string) {
	t.Helper()
	srv := httptest.NewServer(fk)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.Mkdir(data, 0o755)
	os.WriteFile(filepath.Join(dir, "zims.txt"), []byte(list), 0o644)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	e, err := New(Config{
		ListPath:  filepath.Join(dir, "zims.txt"),
		Dir:       data,
		StatePath: filepath.Join(dir, "state.json"),
		BaseURL:   srv.URL + "/zim",
		MaxAge:    catalog.MaxAge{D: 90 * 24 * time.Hour},
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       func() time.Time { return now },
		RetryWait: time.Millisecond,
		UserAgent: "zimsync/test",
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return e, data
}

func byName(s Status) map[string]Archive {
	m := map[string]Archive{}
	for _, a := range s.Archives {
		m[a.Base] = a
	}
	return m
}

func TestCheckStates(t *testing.T) {
	fk := &fakeKiwix{files: map[string][]byte{
		"a/cur_2026-11.zim":   blob(10, 1),
		"a/old_2026-11.zim":   blob(10, 2),
		"a/young_2026-12.zim": blob(10, 3),
		"a/miss_2026-11.zim":  blob(10, 4),
		"a/never_2026-12.zim": blob(10, 5),
	}}
	e, data := setup(t, "a cur\na old\na young\na miss\na never max-age=never\na gone\n", fk)
	for _, f := range []string{"cur_2026-11.zim", "old_2026-08.zim", "young_2026-11.zim", "never_2025-01.zim", "stray_2026-01.zim", "cur_2026-12.zim.part"} {
		os.WriteFile(filepath.Join(data, f), nil, 0o644)
	}
	if err := e.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := e.Status()
	got := map[string]string{}
	for n, a := range byName(s) {
		got[n] = a.State
	}
	want := map[string]string{
		"cur": StateCurrent, "old": StateDue, "young": StateOutdated, "miss": StateMissing,
		"never": StateOutdated, "gone": StateUnavailable,
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: got %s, want %s", n, got[n], w)
		}
	}
	if len(s.Unmanaged) != 1 || s.Unmanaged[0] != "stray_2026-01.zim" {
		t.Errorf("unmanaged: %v", s.Unmanaged)
	}
	if s.Summary.Updates != 4 || s.Summary.Due != 1 || s.Summary.Missing != 1 {
		t.Errorf("summary: %+v", s.Summary)
	}
}

func TestAcquireReplacesOldRelease(t *testing.T) {
	content := blob(300_000, 7)
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": content, "a/y_2026-11.zim": blob(100, 1)}}
	e, data := setup(t, "a x\na y max-age=never\n", fk)
	os.WriteFile(filepath.Join(data, "x_2026-01.zim"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(data, "x_2026-02.zim.part"), []byte("stale"), 0o644)
	os.WriteFile(filepath.Join(data, "y_2026-01.zim"), []byte("old"), 0o644)
	ctx := context.Background()
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(data, "x_2026-11.zim"))
	if string(got) != string(content) {
		t.Fatal("downloaded file differs")
	}
	left, _ := filepath.Glob(filepath.Join(data, "*"))
	if len(left) != 2 {
		t.Errorf("want x_2026-11.zim and y_2026-01.zim (y is never due), got %v", left)
	}
	a := byName(e.Status())["x"]
	if a.State != StateCurrent || a.LastAcquired == nil || a.Size != int64(len(content)) {
		t.Errorf("after: %+v", a)
	}

	// Named: downloaded whatever max-age says.
	if err := e.Acquire(ctx, []string{"y"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(data, "y_2026-11.zim")); err != nil {
		t.Error("named archive not downloaded")
	}
	if err := e.Acquire(ctx, []string{"nope"}); err == nil {
		t.Error("unknown name: want an error")
	}
}

func TestResumeAfterCut(t *testing.T) {
	content := blob(1_000_000, 9)
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": content}}
	fk.cutOnce.Store(1)
	e, data := setup(t, "a x\n", fk)
	ctx := context.Background()
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(data, "x_2026-11.zim"))
	if string(got) != string(content) {
		t.Fatal("resumed file differs")
	}
	if len(fk.rangesSeen) != 1 || fk.rangesSeen[0] == "bytes=0-" {
		t.Errorf("want one resume from the middle, saw %v", fk.rangesSeen)
	}
}

func TestServerWithoutRanges(t *testing.T) {
	content := blob(500_000, 3)
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": content}, noRange: true}
	e, data := setup(t, "a x\n", fk)
	os.WriteFile(filepath.Join(data, "x_2026-11.zim.part"), content[:1000], 0o644)
	ctx := context.Background()
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(data, "x_2026-11.zim"))
	if string(got) != string(content) {
		t.Fatal("file differs after a server ignored the range")
	}
}

func TestChecksumMismatch(t *testing.T) {
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": blob(1000, 1)}, badSum: map[string]bool{"a/x_2026-11.zim": true}}
	e, data := setup(t, "a x\n", fk)
	ctx := context.Background()
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err == nil {
		t.Fatal("want an error")
	}
	if left, _ := filepath.Glob(filepath.Join(data, "*")); len(left) != 0 {
		t.Errorf("bad download should be deleted, left %v", left)
	}
	a := byName(e.Status())["x"]
	if a.State != StateMissing || !strings.Contains(a.Error, "checksum mismatch") {
		t.Errorf("after: %+v", a)
	}
	if e.Status().Summary.Failed != 1 {
		t.Error("failed count")
	}

	// The error survives a restart, through the state file.
	e2, err := New(e.cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	e2.Check(ctx)
	if byName(e2.Status())["x"].Error == "" {
		t.Error("error lost across restart")
	}
}

func TestNotEnoughSpace(t *testing.T) {
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": blob(1000, 1)}}
	e, _ := setup(t, "a x\n", fk)
	e.cfg.Reserve = 1 << 62
	ctx := context.Background()
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err == nil || fk.gets.Load() != 0 {
		t.Fatalf("want a refusal before downloading; err %v, gets %d", err, fk.gets.Load())
	}
	if a := byName(e.Status())["x"]; !strings.Contains(a.Error, "not enough space") {
		t.Errorf("error: %q", a.Error)
	}
}

func TestLibraryWithFakeKiwixManage(t *testing.T) {
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": blob(10, 1)}}
	e, data := setup(t, "a x\n", fk)
	// A stand-in that records its arguments and refuses files named bad*.
	script := filepath.Join(t.TempDir(), "kiwix-manage")
	os.WriteFile(script, []byte(`#!/bin/sh
lib=$1; shift; shift
for f in "$@"; do case "$(basename "$f")" in bad*) echo "invalid zim $f" >&2; exit 1;; esac; done
for f in "$@"; do echo "$(basename "$f")" >> "$lib"; done
`), 0o755)
	e.cfg.KiwixManage = script
	e.cfg.Library = "library.xml"
	e.library.Path = filepath.Join(data, "library.xml")
	os.WriteFile(filepath.Join(data, "bad_2026-01.zim"), nil, 0o644)
	os.WriteFile(filepath.Join(data, "good_2026-01.zim"), nil, 0o644)

	ctx := context.Background()
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err != nil {
		t.Fatal(err)
	}
	lib, _ := os.ReadFile(filepath.Join(data, "library.xml"))
	if string(lib) != "good_2026-01.zim\nx_2026-11.zim\n" {
		t.Errorf("library: %q", lib)
	}
	st := e.Status().Library
	if !strings.Contains(st.Error, "bad_2026-01.zim") {
		t.Errorf("library error should name the bad file: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(data, "library.xml.new")); err == nil {
		t.Error("temp library left behind")
	}
}

func TestUserAgent(t *testing.T) {
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": blob(100, 1)}}
	e, _ := setup(t, "a x\n", fk)
	ctx := context.Background()
	e.cfg.UserAgent = ""
	e.Check(ctx)
	if s := e.Status(); !strings.Contains(s.CheckError, "a") || byName(s)["x"].State != StateUnknown {
		t.Fatalf("without a User-Agent the fake mirror should refuse the listing: %+v", s)
	}
	e.cfg.UserAgent = "zimsync/test"
	e.Check(ctx)
	if err := e.Acquire(ctx, nil); err != nil {
		t.Fatal(err)
	}
}

func TestShortErrors(t *testing.T) {
	fk := &fakeKiwix{files: map[string][]byte{"a/x_2026-11.zim": blob(100, 1)}}
	e, data := setup(t, "a x\n", fk)
	ctx := context.Background()
	e.Check(ctx)
	delete(fk.files, "a/x_2026-11.zim") // gone between the check and the download
	os.Remove(filepath.Join(data, "x_2026-11.zim.part"))
	e.Acquire(ctx, nil)
	msg := byName(e.Status())["x"].Error
	if !strings.HasPrefix(msg, "404 Not Found from 127.0.0.1") || strings.Contains(msg, "/zim/") {
		t.Errorf("want a short error naming the host, got %q", msg)
	}
}
