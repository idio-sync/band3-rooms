package songnames

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	t0 = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	a  = netip.MustParseAddr("203.0.113.1")
	b  = netip.MustParseAddr("203.0.113.2")
	c  = netip.MustParseAddr("203.0.113.3")
)

func open(t *testing.T, limits Limits, blocklist ...string) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "song-names.json")
	s, err := Open(path, limits, blocklist)
	if err != nil {
		t.Fatal(err)
	}
	return s, path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func name(t *testing.T, s *Store, id uint32) Name {
	t.Helper()
	return s.Lookup([]uint32{id})[id]
}

func TestMostAddressesWin(t *testing.T) {
	s, _ := open(t, Limits{})
	must(t, s.Report(a, 7, "Wrong", "Name", t0))
	must(t, s.Report(b, 7, "First Date", "blink-182", t0.Add(time.Second)))
	// a tie goes to the first sent
	if got := name(t, s, 7); got != (Name{"Wrong", "Name"}) {
		t.Fatalf("%+v", got)
	}
	must(t, s.Report(c, 7, "First Date", "blink-182", t0.Add(2*time.Second)))
	if got := name(t, s, 7); got != (Name{"First Date", "blink-182"}) {
		t.Fatalf("%+v", got)
	}
}

func TestOneVoteASongPerAddress(t *testing.T) {
	s, _ := open(t, Limits{})
	// the same address sending again changes nothing
	must(t, s.Report(a, 7, "Spam", "Spam", t0))
	must(t, s.Report(a, 7, "Spam", "Spam", t0))
	must(t, s.Report(b, 7, "Real", "Band", t0.Add(time.Second)))
	must(t, s.Report(c, 7, "Real", "Band", t0.Add(time.Second)))
	if got := name(t, s, 7); got.Name != "Real" {
		t.Fatalf("%+v", got)
	}
	// changing its mind moves its vote, and an emptied name goes
	must(t, s.Report(a, 7, "Real", "Band", t0.Add(2*time.Second)))
	if n := len(s.songs[7]); n != 1 || len(s.songs[7][0].Voters) != 3 {
		t.Fatalf("%d names", n)
	}
}

func TestTidyAndRefuse(t *testing.T) {
	s, _ := open(t, Limits{MaxRunes: 10}, "BadWord")
	must(t, s.Report(a, 1, "  Two\t  Words​ ", " Me\x01 ", t0))
	if got := name(t, s, 1); got != (Name{"Two Words", "Me"}) {
		t.Fatalf("%q", got)
	}
	for _, bad := range []struct{ title, artist string }{
		{"", "x"}, {"x", "   "}, {strings.Repeat("x", 11), "x"}, {"has badword in", "x"}, {"x", "\xff"},
	} {
		if err := s.Report(b, 2, bad.title, bad.artist, t0); err == nil {
			t.Errorf("%q took", bad)
		}
	}
	if err := s.Report(a, 0, "x", "y", t0); err == nil {
		t.Error("ID 0 took")
	}
	if len(s.sortedIDs()) != 1 {
		t.Fatal(s.sortedIDs())
	}
}

func TestLimits(t *testing.T) {
	s, _ := open(t, Limits{PerHour: 2, MaxCandidates: 2, MaxSongs: 3})
	must(t, s.Report(a, 1, "x", "y", t0))
	must(t, s.Report(a, 2, "x", "y", t0))
	if err := s.Report(a, 3, "x", "y", t0.Add(time.Minute)); err == nil {
		t.Fatal("a third in the hour took")
	}
	must(t, s.Report(a, 3, "x", "y", t0.Add(time.Hour)))
	// the store is full: a known song still takes votes, a new one doesn't
	if err := s.Report(b, 4, "x", "y", t0); err == nil {
		t.Fatal("a fourth song took")
	}
	must(t, s.Report(b, 1, "z", "y", t0))
	if err := s.Report(c, 1, "third", "name", t0); err == nil {
		t.Fatal("a third name took")
	}
	s.Forget(t0.Add(2 * time.Hour))
	if len(s.sent) != 0 {
		t.Fatal("hourly counts kept")
	}
}

func TestSaveAndLoad(t *testing.T) {
	s, path := open(t, Limits{})
	must(t, s.Report(a, 1005740, "First Date", "blink-182", t0))
	must(t, s.Save())
	data, err := os.ReadFile(path)
	must(t, err)
	if strings.Contains(string(data), a.String()) {
		t.Fatal("an address was written")
	}
	again, err := Open(path, Limits{}, nil)
	must(t, err)
	if got := name(t, again, 1005740); got != (Name{"First Date", "blink-182"}) {
		t.Fatalf("%+v", got)
	}
	// the same salt: the same address is still one vote
	must(t, again.Report(a, 1005740, "First Date", "blink-182", t0))
	if n := len(again.songs[1005740][0].Voters); n != 1 {
		t.Fatalf("%d voters", n)
	}
	// nothing changed: nothing written
	must(t, os.Remove(path))
	must(t, again.Save())
	if _, err := os.Stat(path); err == nil {
		t.Fatal("saved with no change")
	}
}

func TestBadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	must(t, os.WriteFile(path, []byte("{nope"), 0o644))
	if _, err := Open(path, Limits{}, nil); err == nil {
		t.Fatal("opened")
	}
}

func TestReadBlocklist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "block.txt")
	must(t, os.WriteFile(path, []byte("# comment\none\r\n\n two \n"), 0o644))
	words, err := ReadBlocklist(path)
	must(t, err)
	if strings.Join(words, ",") != "one,two" {
		t.Fatal(words)
	}
}
