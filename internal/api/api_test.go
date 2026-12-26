package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jdinthe/zimsync/internal/catalog"
	"github.com/jdinthe/zimsync/internal/engine"
)

func TestTriggers(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "zims.txt"), []byte("a x\n"), 0o644)
	e, err := engine.New(engine.Config{
		ListPath: filepath.Join(dir, "zims.txt"), Dir: dir, BaseURL: "http://127.0.0.1:1",
		MaxAge: catalog.MaxAge{D: 1}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	h := Handler(e) // no Run loop: the first trigger queues, the second finds it busy

	post := func(path, ctype string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post("/check", ""); w.Code != http.StatusAccepted {
		t.Fatalf("first trigger: %d %s", w.Code, w.Body)
	}
	if w := post("/check", ""); w.Code != http.StatusConflict {
		t.Fatalf("busy trigger: %d", w.Code)
	}
	w := post("/check", "application/x-www-form-urlencoded")
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "error=Already+busy") {
		t.Fatalf("busy form post should go back to the page with a message: %d %s", w.Code, w.Header().Get("Location"))
	}

	r := httptest.NewRequest(http.MethodGet, w.Header().Get("Location"), nil)
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, r)
	if !strings.Contains(pw.Body.String(), "Already busy") {
		t.Error("page should show the message")
	}
	if w := post("/acquire?name=nope", ""); w.Code != http.StatusNotFound {
		t.Errorf("unknown archive: %d", w.Code)
	}
}
