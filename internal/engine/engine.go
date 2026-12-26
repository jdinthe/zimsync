// Package engine keeps a folder of ZIM files in step with an archive list: it checks Kiwix's
// download server for newer releases, downloads the ones that are due, and keeps a kiwix-serve
// library file current.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jdinthe/zimsync/internal/catalog"
)

// Config is how the engine is set up. See main.go for the environment variables.
type Config struct {
	ListPath    string         // the archive list, re-read on every check
	Dir         string         // where the ZIM files live
	StatePath   string         // state file; "" keeps state in memory only
	BaseURL     string         // e.g. https://download.kiwix.org/zim
	CheckEvery  time.Duration  // how often to look for new releases
	MaxAge      catalog.MaxAge // default for entries without max-age=
	AutoAcquire bool           // download due archives after each check
	Reserve     int64          // free space to leave on the disk, in bytes
	Library     string         // library file name in Dir; "" disables
	KiwixManage string         // kiwix-manage binary, used to write the library
	Client      *http.Client
	UserAgent   string // sent with every request; some mirrors refuse Go's default
	Logger      *slog.Logger
	Now         func() time.Time
	Retries     int           // download attempts per file
	RetryWait   time.Duration // wait after the first failed attempt; doubles each time
	StallAfter  time.Duration // give up on a connection that sends nothing for this long
}

// Archive states.
const (
	StateCurrent     = "current"     // the newest release is on disk
	StateOutdated    = "outdated"    // a newer release exists, but the local copy isn't max-age old yet
	StateDue         = "due"         // a newer release exists and will be (or can be) downloaded
	StateMissing     = "missing"     // nothing on disk yet
	StateDownloading = "downloading" // being downloaded now
	StateUnavailable = "unavailable" // the server has no release of it (renamed or removed?)
	StateUnknown     = "unknown"     // the server's listing couldn't be read
)

// Archive is the status of one archive (one base name).
type Archive struct {
	Dir           string     `json:"dir"`
	Base          string     `json:"name"`
	Entry         string     `json:"entry"` // the list line's name, e.g. devdocs_en_*
	MaxAge        string     `json:"max_age"`
	State         string     `json:"state"`
	Local         string     `json:"local,omitempty"`
	LocalRelease  string     `json:"local_release,omitempty"`
	Latest        string     `json:"latest,omitempty"`
	LatestRelease string     `json:"latest_release,omitempty"`
	Size          int64      `json:"size,omitempty"` // of the latest release, once known
	LastAcquired  *time.Time `json:"last_acquired,omitempty"`
	Error         string     `json:"error,omitempty"` // last download failure, cleared by a success
	ErrorAt       *time.Time `json:"error_at,omitempty"`

	maxAge catalog.MaxAge
}

// Summary counts archives by state, for dashboards and alerts.
type Summary struct {
	Archives    int `json:"archives"`
	Current     int `json:"current"`
	Outdated    int `json:"outdated"`
	Due         int `json:"due"`
	Missing     int `json:"missing"`
	Downloading int `json:"downloading"`
	Unavailable int `json:"unavailable"`
	Unknown     int `json:"unknown"`
	Failed      int `json:"failed"`  // archives whose last download failed
	Updates     int `json:"updates"` // outdated + due + missing: newer releases exist
}

// Progress is the download in flight.
type Progress struct {
	File    string    `json:"file"`
	Bytes   int64     `json:"bytes"`
	Total   int64     `json:"total"`
	Started time.Time `json:"started"`
	Rate    int64     `json:"rate"` // bytes per second over this session (resumed bytes excluded)

	startBytes int64
}

// Status is everything /status reports.
type Status struct {
	Version     string     `json:"version"`
	Busy        string     `json:"busy,omitempty"` // "checking" or "downloading"
	CheckedAt   *time.Time `json:"checked_at,omitempty"`
	NextCheck   *time.Time `json:"next_check,omitempty"`
	CheckError  string     `json:"check_error,omitempty"`
	AutoAcquire bool       `json:"auto_acquire"`
	Summary     Summary    `json:"summary"`
	Download    *Progress  `json:"download,omitempty"`
	Disk        *Disk      `json:"disk,omitempty"`
	Library     Library    `json:"library"`
	Archives    []Archive  `json:"archives"`
	Unmanaged   []string   `json:"unmanaged"` // ZIM files on disk that no list entry covers
}

// Library is the state of the kiwix-serve library file.
type Library struct {
	Path      string     `json:"path,omitempty"`
	Books     int        `json:"books,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// Disk is free space where the ZIM files live.
type Disk struct {
	Free  int64 `json:"free"`
	Total int64 `json:"total"`
}

// Engine does the work. Its methods are safe to call from several goroutines; Check and
// Acquire themselves are serialized by Run (or by the caller, outside Run).
type Engine struct {
	cfg     Config
	log     *slog.Logger
	version string
	jobs    chan job

	mu         sync.Mutex
	busy       string
	queued     bool
	checkedAt  *time.Time
	lastRun    *time.Time // last full run (check plus downloads), for the schedule
	nextCheck  *time.Time
	checkError string
	archives   []Archive
	unmanaged  []string
	download   *Progress
	library    Library
	history    map[string]history // by base name; survives the archive disappearing from a check
}

// history is what a check can't rebuild from the disk and the server.
type history struct {
	LastAcquired *time.Time `json:"last_acquired,omitempty"`
	Error        string     `json:"error,omitempty"`
	ErrorAt      *time.Time `json:"error_at,omitempty"`
	Size         int64      `json:"size,omitempty"`
	SizeFile     string     `json:"size_file,omitempty"`
}

type savedState struct {
	CheckedAt *time.Time         `json:"checked_at,omitempty"`
	LastRun   *time.Time         `json:"last_run,omitempty"`
	History   map[string]history `json:"history"`
	Library   Library            `json:"library"`
}

// New makes an engine and loads its saved state.
func New(cfg Config, version string) (*Engine, error) {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: time.Minute,
			IdleConnTimeout:       90 * time.Second,
		}}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Retries <= 0 {
		cfg.Retries = 5
	}
	if cfg.RetryWait <= 0 {
		cfg.RetryWait = 30 * time.Second
	}
	if cfg.StallAfter <= 0 {
		cfg.StallAfter = 2 * time.Minute
	}
	cfg.BaseURL = strings.TrimSuffix(cfg.BaseURL, "/")
	e := &Engine{cfg: cfg, log: cfg.Logger, version: version, jobs: make(chan job, 1), history: map[string]history{}}
	if cfg.Library != "" {
		e.library.Path = filepath.Join(cfg.Dir, cfg.Library)
	}
	if err := e.load(); err != nil {
		return nil, err
	}
	return e, nil
}

func (e *Engine) load() error {
	if e.cfg.StatePath == "" {
		return nil
	}
	b, err := os.ReadFile(e.cfg.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var s savedState
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("reading %s: %w", e.cfg.StatePath, err)
	}
	e.checkedAt, e.lastRun = s.CheckedAt, s.LastRun
	if s.History != nil {
		e.history = s.History
	}
	e.library.UpdatedAt, e.library.Books, e.library.Error = s.Library.UpdatedAt, s.Library.Books, s.Library.Error
	return nil
}

// save writes the state file. Call with mu held.
func (e *Engine) save() {
	if e.cfg.StatePath == "" {
		return
	}
	b, err := json.MarshalIndent(savedState{CheckedAt: e.checkedAt, LastRun: e.lastRun, History: e.history, Library: e.library}, "", "  ")
	if err == nil {
		tmp := e.cfg.StatePath + ".tmp"
		if err = os.WriteFile(tmp, b, 0o644); err == nil {
			err = os.Rename(tmp, e.cfg.StatePath)
		}
	}
	if err != nil {
		e.log.Error("saving state", "err", err)
	}
}

// Status returns a snapshot.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := Status{
		Version:     e.version,
		Busy:        e.busy,
		CheckedAt:   e.checkedAt,
		NextCheck:   e.nextCheck,
		CheckError:  e.checkError,
		AutoAcquire: e.cfg.AutoAcquire,
		Library:     e.library,
		Archives:    append([]Archive(nil), e.archives...),
		Unmanaged:   append([]string{}, e.unmanaged...),
	}
	if s.Archives == nil {
		s.Archives = []Archive{}
	}
	if e.download != nil {
		d := *e.download
		if secs := e.cfg.Now().Sub(d.Started).Seconds(); secs >= 1 {
			d.Rate = int64(float64(d.Bytes-d.startBytes) / secs)
		}
		s.Download = &d
	}
	if free, total, err := diskSpace(e.cfg.Dir); err == nil {
		s.Disk = &Disk{Free: free, Total: total}
	}
	s.Summary = summarize(s.Archives)
	return s
}

func summarize(as []Archive) Summary {
	s := Summary{Archives: len(as)}
	for _, a := range as {
		switch a.State {
		case StateCurrent:
			s.Current++
		case StateOutdated:
			s.Outdated++
		case StateDue:
			s.Due++
		case StateMissing:
			s.Missing++
		case StateDownloading:
			s.Downloading++
		case StateUnavailable:
			s.Unavailable++
		case StateUnknown:
			s.Unknown++
		}
		if a.Error != "" {
			s.Failed++
		}
	}
	s.Updates = s.Outdated + s.Due + s.Missing + s.Downloading
	return s
}

// Check reads the list, the local folder and the server's listings, and works out the state
// of every archive. It downloads nothing.
func (e *Engine) Check(ctx context.Context) error {
	e.setBusy("checking")
	defer e.setBusy("")

	entries, err := e.readList()
	if err != nil {
		e.mu.Lock()
		e.checkError = err.Error()
		e.mu.Unlock()
		return err
	}
	local, err := e.localFiles()
	if err != nil {
		e.mu.Lock()
		e.checkError = err.Error()
		e.mu.Unlock()
		return err
	}

	// One listing per directory.
	listings := map[string][]string{}
	listErr := map[string]error{}
	for _, en := range entries {
		if _, done := listings[en.Dir]; done || listErr[en.Dir] != nil {
			continue
		}
		files, err := e.listing(ctx, en.Dir)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.log.Warn("reading listing", "dir", en.Dir, "err", err)
			listErr[en.Dir] = err
			continue
		}
		listings[en.Dir] = files
	}

	now := e.cfg.Now()
	e.mu.Lock()
	defer e.mu.Unlock()
	prev := map[string]Archive{}
	for _, a := range e.archives {
		prev[a.Base] = a
	}
	var out []Archive
	claimed := map[string]bool{} // base names already covered by an earlier line
	for _, en := range entries {
		up := catalog.Group(en, listings[en.Dir])
		have := catalog.Group(en, local)
		bases := map[string]bool{}
		for b := range up {
			bases[b] = true
		}
		for b := range have {
			bases[b] = true
		}
		names := make([]string, 0, len(bases))
		for b := range bases {
			names = append(names, b)
		}
		sort.Strings(names)
		if len(names) == 0 {
			// Nothing upstream or on disk: still report the line, so a typo shows up.
			a := Archive{Dir: en.Dir, Base: en.Name, Entry: en.Name, State: StateUnavailable}
			if listErr[en.Dir] != nil {
				a.State = StateUnknown
			}
			a.maxAge = e.maxAge(en)
			a.MaxAge = a.maxAge.String()
			out = append(out, a)
			continue
		}
		for _, b := range names {
			if claimed[b] {
				continue
			}
			claimed[b] = true
			a := Archive{Dir: en.Dir, Base: b, Entry: en.Name}
			a.maxAge = e.maxAge(en)
			a.MaxAge = a.maxAge.String()
			if rs := have[b]; len(rs) > 0 {
				a.Local, a.LocalRelease = rs[0].File, rs[0].Release
			}
			if rs := up[b]; len(rs) > 0 {
				a.Latest, a.LatestRelease = rs[0].File, rs[0].Release
			}
			h := e.history[b]
			a.LastAcquired, a.Error, a.ErrorAt = h.LastAcquired, h.Error, h.ErrorAt
			if h.SizeFile == a.Latest {
				a.Size = h.Size
			}
			switch {
			case listErr[en.Dir] != nil:
				a.State = StateUnknown
				if p, ok := prev[b]; ok && p.Latest != "" {
					a.Latest, a.LatestRelease, a.Size = p.Latest, p.LatestRelease, p.Size
				}
			case a.Latest == "":
				a.State = StateUnavailable
			case a.Local == "":
				a.State = StateMissing
			case !catalog.Newer(a.LatestRelease, a.LocalRelease):
				a.State = StateCurrent
			case a.maxAge.Due(a.LocalRelease, now):
				a.State = StateDue
			default:
				a.State = StateOutdated
			}
			out = append(out, a)
		}
	}

	var unmanaged []string
	for _, f := range local {
		managed := false
		for _, en := range entries {
			if _, _, ok := en.Match(f); ok {
				managed = true
				break
			}
		}
		if !managed {
			unmanaged = append(unmanaged, f)
		}
	}

	e.archives, e.unmanaged = out, unmanaged
	e.checkedAt = &now
	e.checkError = ""
	if len(listErr) > 0 {
		dirs := make([]string, 0, len(listErr))
		for d := range listErr {
			dirs = append(dirs, d)
		}
		sort.Strings(dirs)
		e.checkError = "couldn't read the listing for " + strings.Join(dirs, ", ")
	}
	e.save()
	s := summarize(out)
	e.log.Info("checked", "archives", s.Archives, "current", s.Current, "outdated", s.Outdated,
		"due", s.Due, "missing", s.Missing, "unavailable", s.Unavailable, "unknown", s.Unknown)
	return nil
}

func (e *Engine) maxAge(en catalog.Entry) catalog.MaxAge {
	if en.MaxAge != nil {
		return *en.MaxAge
	}
	return e.cfg.MaxAge
}

func (e *Engine) readList() ([]catalog.Entry, error) {
	f, err := os.Open(e.cfg.ListPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	entries, err := catalog.ParseList(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", e.cfg.ListPath, err)
	}
	return entries, nil
}

// localFiles lists the complete ZIM files in Dir.
func (e *Engine) localFiles() ([]string, error) {
	des, err := os.ReadDir(e.cfg.Dir)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, d := range des {
		if d.Type().IsRegular() && strings.HasSuffix(d.Name(), ".zim") {
			files = append(files, d.Name())
		}
	}
	return files, nil
}

func (e *Engine) listing(ctx context.Context, dir string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.cfg.BaseURL+"/"+dir+"/", nil)
	if err != nil {
		return nil, err
	}
	resp, err := e.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, statusError(resp)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	return catalog.ParseListing(string(b)), nil
}

// do sends a request with zimsync's User-Agent.
func (e *Engine) do(req *http.Request) (*http.Response, error) {
	if e.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", e.cfg.UserAgent)
	}
	return e.cfg.Client.Do(req)
}

// statusError describes a bad response by status and the host that sent it (after
// redirects: usually a mirror), without the long URL.
func statusError(resp *http.Response) error {
	return fmt.Errorf("%s from %s", resp.Status, resp.Request.URL.Host)
}

func (e *Engine) setBusy(s string) {
	e.mu.Lock()
	e.busy = s
	e.mu.Unlock()
}
