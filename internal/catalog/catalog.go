// Package catalog parses the archive list (zims.txt) and Kiwix's download directory listings,
// and works out which ZIM file is the newest release of each archive.
package catalog

import (
	"bufio"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Entry is one line of the archive list: "<dir> <name> [max-age=<age>]".
type Entry struct {
	Dir    string  // directory under the download root, e.g. "wikipedia"
	Name   string  // archive name, e.g. "wikipedia_en_all_maxi"; may end in * to match many
	MaxAge *MaxAge // nil: use the default
	Line   int

	re *regexp.Regexp
}

var (
	dirRe  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	nameRe = regexp.MustCompile(`^[A-Za-z0-9._+-]+\*?$`)
	// Release in a file name: 2026-11, sometimes with a letter for a rebuild (2026-11c).
	fileRe = regexp.MustCompile(`^(.+)_([0-9]{4}-[0-9]{2}[a-z]?)\.zim$`)
)

// ParseList reads an archive list. Comments start with # and run to the end of the line.
func ParseList(r io.Reader) ([]Entry, error) {
	var entries []Entry
	sc := bufio.NewScanner(r)
	n := 0
	for sc.Scan() {
		n++
		line := sc.Text()
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) < 2 {
			return nil, fmt.Errorf("line %d: want \"<dir> <name>\", got %q", n, strings.TrimSpace(line))
		}
		e := Entry{Dir: f[0], Name: f[1], Line: n}
		if !dirRe.MatchString(e.Dir) {
			return nil, fmt.Errorf("line %d: bad directory %q", n, e.Dir)
		}
		if !nameRe.MatchString(e.Name) {
			return nil, fmt.Errorf("line %d: bad name %q (letters, digits, . _ + - and an optional trailing *)", n, e.Name)
		}
		for _, opt := range f[2:] {
			k, v, ok := strings.Cut(opt, "=")
			switch {
			case ok && k == "max-age":
				m, err := ParseMaxAge(v)
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", n, err)
				}
				e.MaxAge = &m
			default:
				return nil, fmt.Errorf("line %d: unknown option %q (known: max-age=<age>)", n, opt)
			}
		}
		prefix, wild := strings.CutSuffix(e.Name, "*")
		pat := regexp.QuoteMeta(prefix)
		if wild {
			pat += `[^/]*`
		}
		e.re = regexp.MustCompile(`^(` + pat + `)_([0-9]{4}-[0-9]{2}[a-z]?)\.zim$`)
		entries = append(entries, e)
	}
	return entries, sc.Err()
}

// Match reports whether file is a release of this entry, and returns the archive's base name
// (the file name without the release) and the release.
func (e Entry) Match(file string) (base, release string, ok bool) {
	m := e.re.FindStringSubmatch(file)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// ParseFile splits any ZIM file name into base name and release.
func ParseFile(file string) (base, release string, ok bool) {
	m := fileRe.FindStringSubmatch(file)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// ReleaseTime is the first day of a release's month.
func ReleaseTime(release string) (time.Time, bool) {
	if len(release) < 7 {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01", release[:7])
	return t, err == nil
}

// Newer reports whether release a is newer than b. Release strings sort lexically
// (2026-11 < 2026-11c < 2026-12).
func Newer(a, b string) bool { return a > b }

var hrefRe = regexp.MustCompile(`href="([^"]+\.zim)"`)

// ParseListing returns the ZIM file names linked from an HTML directory listing.
func ParseListing(html string) []string {
	seen := map[string]bool{}
	var files []string
	for _, m := range hrefRe.FindAllStringSubmatch(html, -1) {
		f, err := url.PathUnescape(m[1])
		if err != nil || strings.Contains(f, "/") || seen[f] {
			continue
		}
		seen[f] = true
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}

// Release is one archive's files, local or upstream, newest first.
type Release struct {
	File    string
	Release string
}

// Group collects the files matching entry into base name -> releases, newest first.
func Group(e Entry, files []string) map[string][]Release {
	out := map[string][]Release{}
	for _, f := range files {
		if b, r, ok := e.Match(f); ok {
			out[b] = append(out[b], Release{File: f, Release: r})
		}
	}
	for _, rs := range out {
		sort.Slice(rs, func(i, j int) bool { return Newer(rs[i].Release, rs[j].Release) })
	}
	return out
}

// MaxAge says how old a local copy may get before a newer release is downloaded.
// Never: report newer releases but don't download them unless asked.
type MaxAge struct {
	Never bool
	D     time.Duration
}

// ParseMaxAge parses "90d", "12h", "0" (take every release) or "never".
func ParseMaxAge(s string) (MaxAge, error) {
	if s == "never" {
		return MaxAge{Never: true}, nil
	}
	d, err := ParseDuration(s)
	if err != nil {
		return MaxAge{}, fmt.Errorf("bad max-age %q: want e.g. 90d, 0 or never", s)
	}
	return MaxAge{D: d}, nil
}

func (m MaxAge) String() string {
	if m.Never {
		return "never"
	}
	return FormatDuration(m.D)
}

// Due reports whether a local copy of the given release should be replaced by a newer one.
func (m MaxAge) Due(local string, now time.Time) bool {
	if m.Never {
		return false
	}
	t, ok := ReleaseTime(local)
	if !ok {
		return true
	}
	return now.Sub(t) >= m.D
}

// ParseDuration is time.ParseDuration plus a "d" (day) unit, as in "90d".
func ParseDuration(s string) (time.Duration, error) {
	if s == "0" {
		return 0, nil
	}
	if n, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(n)
		if err != nil || days < 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("bad duration %q", s)
	}
	return d, nil
}

// FormatDuration prints whole days as "90d", anything else as Go does.
func FormatDuration(d time.Duration) string {
	if d == 0 {
		return "0"
	}
	if d%(24*time.Hour) == 0 {
		return strconv.Itoa(int(d/(24*time.Hour))) + "d"
	}
	return d.String()
}

// ParseSize parses a byte count: 1048576, 500MB, 20GB, 1.5TB (decimal units; KiB/MiB/GiB binary).
func ParseSize(s string) (int64, error) {
	units := []struct {
		suffix string
		mult   float64
	}{
		{"KiB", 1 << 10}, {"MiB", 1 << 20}, {"GiB", 1 << 30}, {"TiB", 1 << 40},
		{"KB", 1e3}, {"MB", 1e6}, {"GB", 1e9}, {"TB", 1e12}, {"B", 1},
	}
	s = strings.TrimSpace(s)
	for _, u := range units {
		if n, ok := strings.CutSuffix(s, u.suffix); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
			if err != nil || f < 0 {
				return 0, fmt.Errorf("bad size %q", s)
			}
			return int64(f * u.mult), nil
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("bad size %q: want e.g. 20GB", s)
	}
	return n, nil
}

// FormatSize prints a byte count with a decimal unit, like df -H.
func FormatSize(n int64) string {
	f := float64(n)
	for _, u := range []string{"B", "KB", "MB", "GB", "TB"} {
		if f < 1000 || u == "TB" {
			if u == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
		f /= 1000
	}
	return ""
}
