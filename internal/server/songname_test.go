package server

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/idio-sync/band3-rooms/internal/protocol"
)

type report struct {
	from          netip.Addr
	id            uint32
	title, artist string
}

// fakeNames records what the server hands on, and refuses titles of "refuse".
type fakeNames struct {
	mu   sync.Mutex
	got  []report
	seen chan struct{}
}

func newFakeNames() *fakeNames { return &fakeNames{seen: make(chan struct{}, 256)} }

func (f *fakeNames) Report(from netip.Addr, id uint32, title, artist string, _ time.Time) error {
	if title == "refuse" {
		return errors.New("refused for the test")
	}
	f.mu.Lock()
	f.got = append(f.got, report{from, id, title, artist})
	f.mu.Unlock()
	f.seen <- struct{}{}
	return nil
}

func (f *fakeNames) wait(t *testing.T, n int) []report {
	t.Helper()
	for range n {
		select {
		case <-f.seen:
		case <-time.After(2 * time.Second):
			t.Fatal("no song name arrived")
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]report(nil), f.got...)
}

func (c *client) songName(id uint32, title, artist string) {
	c.send(protocol.EncodeSongName(protocol.SongName{SongID: id, Title: title, Artist: artist}))
}

// band3 sends names with no login, right after its hello; the server says it
// takes them, and hands them on with the address they came from.
func TestSongNamesAfterHello(t *testing.T) {
	names := newFakeNames()
	ts := start(t, func(c *Config) { c.SongNames = names })
	c := ts.connect()
	_, info := c.helloInfo(true, band3Version)
	if info.Features&protocol.FeatureSongNames == 0 {
		t.Fatalf("%+v", info)
	}
	c.songName(1005740, "First Date", "blink-182")
	c.songName(2136648770, "Son of a Preacher Man", "Dusty Springfield")
	got := names.wait(t, 2)
	want := []report{
		{netip.MustParseAddr("127.0.0.1"), 1005740, "First Date", "blink-182"},
		{netip.MustParseAddr("127.0.0.1"), 2136648770, "Son of a Preacher Man", "Dusty Springfield"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%v", got)
	}
	ts.waitLog(`song name from #1: 1005740 "First Date" by "blink-182"`)
	c.songName(5, "refuse", "x")
	ts.waitLog(`song name from #1: 5 "refuse" by "x" not taken: refused for the test`)
	// nothing comes back, and the connection stays
	if !c.silent(200 * time.Millisecond) {
		t.Fatal("sent something back")
	}
	c.echo(3)
	expect(c, protocol.EchoReplyType, protocol.DecodeEchoReply)
}

// Without a store the server neither says it takes names nor takes them.
func TestNoSongNamesWithoutAStore(t *testing.T) {
	ts := start(t, nil)
	c := ts.connect()
	_, info := c.helloInfo(true, band3Version)
	if info.Features&protocol.FeatureSongNames != 0 {
		t.Fatalf("%+v", info)
	}
	c.songName(1, "x", "y")
	ts.waitLog(fmt.Sprintf("unknown type %d from #1, ignored", protocol.SongNameType))
}

// RB3Enhanced never sends one, but if anything not band3 does, it's any unknown type.
func TestOthersSongNameIsAnUnknownType(t *testing.T) {
	names := newFakeNames()
	ts := start(t, func(c *Config) { c.SongNames = names })
	c := ts.connect()
	c.loginAs("3.2.0", "rb3e", "192.168.1.3")
	c.songName(1, "x", "y")
	ts.waitLog(fmt.Sprintf(`unknown type %d from #1 ("rb3e"), ignored`, protocol.SongNameType))
	if len(names.got) != 0 {
		t.Fatal("handed on")
	}
}

func TestSongNamesPerConnectionAreLimited(t *testing.T) {
	names := newFakeNames()
	ts := start(t, func(c *Config) { c.SongNames = names })
	c := ts.connect()
	c.hello(true, band3Version)
	for i := range SongNameLimit + 3 {
		c.songName(uint32(i+1), "x", "y")
	}
	names.wait(t, SongNameLimit)
	ts.waitLog(fmt.Sprintf("song name from #1: over %d, ignored from now on", SongNameLimit))
	if n := ts.log.count("ignored from now on"); n != 1 {
		t.Fatalf("logged %d times", n)
	}
}

func TestShortSongNameIsClosed(t *testing.T) {
	ts := start(t, func(c *Config) { c.SongNames = newFakeNames() })
	c := ts.connect()
	c.hello(true, band3Version)
	c.send(protocol.Frame(protocol.SongNameType, []byte{1, 2, 3}))
	c.expectClosed()
	ts.waitLog("close #1: short SongName (3 bytes)")
}
