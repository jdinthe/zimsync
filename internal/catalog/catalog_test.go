package catalog

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseList(t *testing.T) {
	in := `# comment
wikipedia   wikipedia_en_all_maxi   max-age=180d  # big one
devdocs devdocs_en_*

stack_exchange  cooking.stackexchange.com_en_all max-age=never
other zimgit-knots_en max-age=0
`
	es, err := ParseList(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 4 {
		t.Fatalf("got %d entries", len(es))
	}
	if es[0].MaxAge == nil || es[0].MaxAge.D != 180*24*time.Hour {
		t.Errorf("max-age: %+v", es[0].MaxAge)
	}
	if es[1].MaxAge != nil {
		t.Errorf("default max-age should be nil")
	}
	if !es[2].MaxAge.Never || es[3].MaxAge.D != 0 || es[3].MaxAge.Never {
		t.Errorf("never/0: %+v %+v", es[2].MaxAge, es[3].MaxAge)
	}

	for _, bad := range []string{"wikipedia", "wiki pedia/x name", "a b c", "a b max-age=soon", "a b*c"} {
		if _, err := ParseList(strings.NewReader(bad)); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestMatch(t *testing.T) {
	es, _ := ParseList(strings.NewReader("devdocs devdocs_en_go\ndevdocs devdocs_en_g*\nwikipedia wikipedia_en_all\nlibretexts libretexts.org_en_med\n"))
	cases := []struct {
		entry      int
		file, base string
		ok         bool
	}{
		{0, "devdocs_en_go_2026-10.zim", "devdocs_en_go", true},
		{0, "devdocs_en_godot_2026-10.zim", "", false}, // go isn't godot
		{1, "devdocs_en_godot_2026-10.zim", "devdocs_en_godot", true},
		{1, "devdocs_en_go_2026-10.zim", "devdocs_en_go", true},
		{2, "wikipedia_en_all_maxi_2026-10.zim", "", false}, // the date keeps the names apart
		{2, "wikipedia_en_all_2026-11c.zim", "wikipedia_en_all", true},
		{3, "libretexts.org_en_med_2026-01.zim", "libretexts.org_en_med", true},
		{3, "libretextsXorg_en_med_2026-01.zim", "", false}, // . is literal
		{0, "devdocs_en_go_2026-10.zim.part", "", false},
	}
	for _, c := range cases {
		b, _, ok := es[c.entry].Match(c.file)
		if ok != c.ok || b != c.base {
			t.Errorf("entry %d, %s: got %q %v, want %q %v", c.entry, c.file, b, ok, c.base, c.ok)
		}
	}
}

func TestListingAndGroup(t *testing.T) {
	html := `<a href="?C=N">Name</a>
<a href="wikipedia_en_all_maxi_2026-08.zim">x</a>
<a href="wikipedia_en_all_maxi_2026-10.zim">x</a>
<a href="wikipedia_en_all_maxi_2026-10.zim.torrent">x</a>
<a href="wikipedia_en_all_maxi_2026-10a.zim">x</a>
<a href="wikipedia_en_all_nopic_2026-11.zim">x</a>
<a href="../other/x_2026-01.zim">x</a>`
	files := ParseListing(html)
	want := []string{"wikipedia_en_all_maxi_2026-08.zim", "wikipedia_en_all_maxi_2026-10.zim", "wikipedia_en_all_maxi_2026-10a.zim", "wikipedia_en_all_nopic_2026-11.zim"}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("listing: %v", files)
	}
	es, _ := ParseList(strings.NewReader("wikipedia wikipedia_en_all_maxi"))
	g := Group(es[0], files)
	rs := g["wikipedia_en_all_maxi"]
	if len(g) != 1 || len(rs) != 3 || rs[0].Release != "2026-10a" || rs[2].Release != "2026-08" {
		t.Fatalf("group: %+v", g)
	}
}

func TestDue(t *testing.T) {
	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	m90, _ := ParseMaxAge("90d")
	never, _ := ParseMaxAge("never")
	zero, _ := ParseMaxAge("0")
	if m90.Due("2026-11", now) {
		t.Error("a month-old copy isn't 90 days old")
	}
	if !m90.Due("2026-08", now) {
		t.Error("an August copy is over 90 days old in late December")
	}
	if never.Due("2000-01", now) {
		t.Error("never is never due")
	}
	if !zero.Due("2026-12", now) {
		t.Error("0 takes every release")
	}
}

func TestSizes(t *testing.T) {
	for in, want := range map[string]int64{"20GB": 20e9, "1.5 TB": 1.5e12, "512MiB": 512 << 20, "1000": 1000} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("%s: %d %v", in, got, err)
		}
	}
	if FormatSize(119_400_000_000) != "119.4 GB" {
		t.Error(FormatSize(119_400_000_000))
	}
	if d, _ := ParseDuration("7d"); FormatDuration(d) != "7d" {
		t.Error(FormatDuration(d))
	}
}
