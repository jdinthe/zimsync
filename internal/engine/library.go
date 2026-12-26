package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RebuildLibrary rewrites the kiwix-serve library file from the ZIM files in Dir, using
// kiwix-manage so the file's format always matches the Kiwix version. The new file replaces
// the old one in a single rename; kiwix-serve --monitorLibrary notices and reloads.
func (e *Engine) RebuildLibrary(ctx context.Context) (err error) {
	if e.library.Path == "" {
		return nil
	}
	books := 0
	defer func() {
		now := e.cfg.Now()
		e.mu.Lock()
		defer e.mu.Unlock()
		if err != nil {
			e.library.Error = err.Error()
		} else {
			e.library.Error, e.library.UpdatedAt, e.library.Books = "", &now, books
		}
		e.save()
	}()

	files, err := e.localFiles()
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return errors.New("no ZIM files to put in the library")
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(e.cfg.Dir, f)
	}

	tmp := e.library.Path + ".new"
	os.Remove(tmp)
	defer os.Remove(tmp)
	if _, err := e.manage(ctx, tmp, paths...); err != nil {
		// One bad file fails the lot: add them one at a time and skip the bad ones.
		e.log.Warn("kiwix-manage failed on the whole folder; adding files one by one", "err", err)
		os.Remove(tmp)
		var bad []string
		for _, p := range paths {
			if _, err := e.manage(ctx, tmp, p); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				e.log.Error("kiwix-manage can't add file; leaving it out of the library", "file", filepath.Base(p), "err", err)
				bad = append(bad, filepath.Base(p))
			}
		}
		books = len(paths) - len(bad)
		if books == 0 {
			return fmt.Errorf("kiwix-manage couldn't add any file: %w", err)
		}
		if err := os.Rename(tmp, e.library.Path); err != nil {
			return err
		}
		return fmt.Errorf("left out of the library (kiwix-manage refused them): %s", strings.Join(bad, ", "))
	}
	books = len(paths)
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, e.library.Path); err != nil {
		return err
	}
	e.log.Info("library updated", "path", e.library.Path, "books", books)
	return nil
}

func (e *Engine) manage(ctx context.Context, library string, zims ...string) (string, error) {
	args := append([]string{library, "add"}, zims...)
	cmd := exec.CommandContext(ctx, e.cfg.KiwixManage, args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err != nil {
		msg := strings.TrimSpace(out.String())
		if len(msg) > 500 {
			msg = msg[:500] + "…"
		}
		if msg != "" {
			err = fmt.Errorf("%w: %s", err, msg)
		}
	}
	return out.String(), err
}
