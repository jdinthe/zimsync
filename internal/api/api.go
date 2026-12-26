// Package api serves zimsync's status and triggers over HTTP.
//
//	GET  /            status page for people
//	GET  /status      status as JSON (for Home Assistant's REST sensor)
//	GET  /healthz     200 while the process is up
//	POST /check       look for new releases now (downloads follow if ZIMSYNC_ACQUIRE=auto)
//	POST /acquire     download what's due or missing; ?name=<archive> (repeatable) downloads
//	                  those archives' newest releases whatever their max-age
package api

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"time"

	"github.com/jdinthe/zimsync/internal/catalog"
	"github.com/jdinthe/zimsync/internal/engine"
)

//go:embed page.html
var files embed.FS

var page = template.Must(template.New("page.html").Funcs(template.FuncMap{
	"size": catalog.FormatSize,
	"when": func(t *time.Time) string {
		if t == nil {
			return "never"
		}
		return t.Local().Format("Jan 2, 15:04")
	},
	"pct": func(a, b int64) int64 {
		if b <= 0 {
			return 0
		}
		return a * 100 / b
	},
	// eta is the time left for a download at its current rate, roughly.
	"eta": func(d engine.Progress) string {
		if d.Rate <= 0 || d.Total <= d.Bytes {
			return ""
		}
		left := time.Duration((d.Total-d.Bytes)/d.Rate) * time.Second
		switch {
		case left < time.Minute:
			return "under a minute left"
		case left < time.Hour:
			return fmt.Sprintf("%d min left", int(left.Minutes()))
		default:
			return fmt.Sprintf("%dh %02dm left", int(left.Hours()), int(left.Minutes())%60)
		}
	},
	"downloadable": func(a engine.Archive) bool {
		switch a.State {
		case engine.StateOutdated, engine.StateDue, engine.StateMissing:
			return true
		}
		return false
	},
}).ParseFS(files, "page.html"))

// view is the status page's data: the status, with archives sorted into sections.
type view struct {
	engine.Status
	Flash     string
	Attention []engine.Archive // failed, unavailable or unknown
	Next      []engine.Archive // downloading, due or missing
	Waiting   []engine.Archive // outdated: newer release, local copy not max-age old yet
	Current   []engine.Archive
}

func newView(s engine.Status, flash string) view {
	v := view{Status: s, Flash: flash}
	for _, a := range s.Archives {
		switch {
		case a.Error != "" || a.State == engine.StateUnavailable || a.State == engine.StateUnknown:
			v.Attention = append(v.Attention, a)
		case a.State == engine.StateDownloading || a.State == engine.StateDue || a.State == engine.StateMissing:
			v.Next = append(v.Next, a)
		case a.State == engine.StateOutdated:
			v.Waiting = append(v.Waiting, a)
		default:
			v.Current = append(v.Current, a)
		}
	}
	return v
}

// Handler returns the HTTP handler.
func Handler(e *engine.Engine) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(w, newView(e.Status(), r.URL.Query().Get("error"))); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, e.Status())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /check", func(w http.ResponseWriter, r *http.Request) {
		respond(w, r, e.TriggerCheck())
	})
	mux.HandleFunc("POST /acquire", func(w http.ResponseWriter, r *http.Request) {
		respond(w, r, e.TriggerAcquire(r.URL.Query()["name"]))
	})
	return mux
}

func respond(w http.ResponseWriter, r *http.Request, err error) {
	// The status page's buttons post a form: send them back to the page, with any error.
	if r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
		to := "/"
		if err != nil {
			to += "?error=" + url.QueryEscape(message(err))
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
		return
	}
	switch {
	case errors.Is(err, engine.ErrBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": message(err)})
	case errors.Is(err, engine.ErrUnknownArchive):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": message(err)})
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": message(err)})
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "started"})
	}
}

func message(err error) string {
	switch {
	case errors.Is(err, engine.ErrBusy):
		return "Already busy: a check or download is running. Try again once it's done."
	case errors.Is(err, engine.ErrUnknownArchive):
		return "No such archive (names are as /status lists them; run a check after editing the list)."
	}
	return err.Error()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}
