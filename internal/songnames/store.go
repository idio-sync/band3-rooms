// Package songnames keeps the titles and artists games report for numeric song
// IDs (protocol.SongName), so a status page can name the songs GoCentral keeps
// scores under that aren't on the disc: DLC, Rock Band Network songs and
// customs, whose IDs no fixed list covers.
//
// Anyone can send a name, so a name is a vote: each address counts once per
// song, and the name most addresses sent is the one given out (the first one
// sent, between equals). Addresses are kept only as salted hashes. A store
// also caps how much one address can send an hour, how long a name is, how
// many names one song can have, and how many songs it holds, and can turn
// away names holding a blocked word.
package songnames

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits are a store's caps; zero values take the defaults.
type Limits struct {
	PerHour       int // names one address may send an hour
	MaxRunes      int // a title or artist, after tidying
	MaxCandidates int // different names one song may have
	MaxVoters     int // addresses counted for one name; more change nothing
	MaxSongs      int // songs the store holds
}

func (l Limits) withDefaults() Limits {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&l.PerHour, 120)
	def(&l.MaxRunes, 120)
	def(&l.MaxCandidates, 8)
	def(&l.MaxVoters, 1000)
	def(&l.MaxSongs, 200000)
	return l
}

// Name is a song's title and artist.
type Name struct {
	Name   string `json:"name"`
	Artist string `json:"artist"`
}

type candidate struct {
	Name   string    `json:"name"`
	Artist string    `json:"artist"`
	First  time.Time `json:"first"`
	Voters []string  `json:"voters"` // salted hashes of the addresses that sent it
}

// file is what the store keeps on disk.
type file struct {
	Version int                     `json:"version"`
	Salt    string                  `json:"salt"`
	Songs   map[string][]*candidate `json:"songs"`
}

// Store is safe for use from any goroutine.
type Store struct {
	path      string
	limits    Limits
	blocklist []string

	mu    sync.Mutex
	salt  []byte
	songs map[uint32][]*candidate
	dirty bool
	sent  map[netip.Addr]*window
}

// window counts an address's names in the hour it started.
type window struct {
	start time.Time
	count int
}

// Open loads the store at path, or starts an empty one if there's no file yet.
// blocklist is lower-case words a title or artist may not contain.
func Open(path string, limits Limits, blocklist []string) (*Store, error) {
	s := &Store{
		path:   path,
		limits: limits.withDefaults(),
		songs:  map[uint32][]*candidate{},
		sent:   map[netip.Addr]*window{},
	}
	for _, w := range blocklist {
		if w = strings.ToLower(strings.TrimSpace(w)); w != "" {
			s.blocklist = append(s.blocklist, w)
		}
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		s.salt = make([]byte, 16)
		_, _ = rand.Read(s.salt)
		s.dirty = true
		return s, nil
	case err != nil:
		return nil, err
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if s.salt, err = hex.DecodeString(f.Salt); err != nil || len(s.salt) < 16 {
		return nil, fmt.Errorf("%s: bad salt", path)
	}
	for key, cands := range f.Songs {
		var id uint32
		if _, err := fmt.Sscan(key, &id); err != nil || id == 0 || len(cands) == 0 {
			continue
		}
		s.songs[id] = cands
	}
	return s, nil
}

// ReadBlocklist reads one word a line; blank lines and lines starting with # are skipped.
func ReadBlocklist(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var words []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			words = append(words, line)
		}
	}
	return words, nil
}

// tidy trims a title or artist, folds runs of spaces into one and drops
// control characters; ok is false when nothing is left or it's too long.
func (s *Store) tidy(text string) (string, bool) {
	if !utf8.ValidString(text) {
		return "", false
	}
	var b strings.Builder
	space := false
	for _, r := range text {
		switch {
		case unicode.IsSpace(r):
			space = true
		case unicode.IsControl(r) || r == utf8.RuneError || unicode.Is(unicode.Cf, r):
			// dropped: invisible, and no part of a name
		default:
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		}
	}
	out := b.String()
	return out, out != "" && utf8.RuneCountInString(out) <= s.limits.MaxRunes
}

func (s *Store) blocked(text string) bool {
	lower := strings.ToLower(text)
	for _, w := range s.blocklist {
		if strings.Contains(lower, w) {
			return true
		}
	}
	return false
}

func (s *Store) voter(from netip.Addr) string {
	h := sha256.New()
	h.Write(s.salt)
	b, _ := from.Unmap().MarshalBinary()
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)[:12])
}

// Report counts `from`'s vote for id's name. An address that sent another name
// for the song before has its vote moved. The error says why a name wasn't
// taken; it's for the log, not the game, which isn't told.
func (s *Store) Report(from netip.Addr, id uint32, title, artist string, now time.Time) error {
	if id == 0 {
		return errors.New("song ID 0")
	}
	title, okTitle := s.tidy(title)
	artist, okArtist := s.tidy(artist)
	if !okTitle || !okArtist {
		return errors.New("empty, too long or not UTF-8")
	}
	if s.blocked(title) || s.blocked(artist) {
		return errors.New("holds a blocked word")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.sent[from]
	if w == nil || now.Sub(w.start) >= time.Hour {
		w = &window{start: now}
		s.sent[from] = w
	}
	if w.count >= s.limits.PerHour {
		return fmt.Errorf("over %d names an hour from this address", s.limits.PerHour)
	}
	w.count++

	cands, known := s.songs[id]
	if !known && len(s.songs) >= s.limits.MaxSongs {
		return fmt.Errorf("the store is full (%d songs)", s.limits.MaxSongs)
	}
	voter := s.voter(from)
	var mine *candidate
	for _, c := range cands {
		if c.Name == title && c.Artist == artist {
			mine = c
		}
	}
	if mine != nil && contains(mine.Voters, voter) {
		return nil // already counted
	}
	if mine == nil && len(cands) >= s.limits.MaxCandidates {
		return fmt.Errorf("song %d has %d names already", id, len(cands))
	}
	// one vote a song: taken back from any other name
	kept := cands[:0]
	for _, c := range cands {
		if c != mine {
			c.Voters = remove(c.Voters, voter)
			if len(c.Voters) == 0 {
				continue
			}
		}
		kept = append(kept, c)
	}
	cands = kept
	if mine == nil {
		mine = &candidate{Name: title, Artist: artist, First: now.UTC()}
		cands = append(cands, mine)
	}
	if len(mine.Voters) < s.limits.MaxVoters {
		mine.Voters = append(mine.Voters, voter)
	}
	s.songs[id] = cands
	s.dirty = true
	return nil
}

// Lookup gives the winning name of each of ids the store has one for.
func (s *Store) Lookup(ids []uint32) map[uint32]Name {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[uint32]Name{}
	for _, id := range ids {
		if best := winner(s.songs[id]); best != nil {
			out[id] = Name{Name: best.Name, Artist: best.Artist}
		}
	}
	return out
}

// Songs is how many songs the store has names for.
func (s *Store) Songs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.songs)
}

func winner(cands []*candidate) *candidate {
	var best *candidate
	for _, c := range cands {
		if best == nil || len(c.Voters) > len(best.Voters) ||
			(len(c.Voters) == len(best.Voters) && c.First.Before(best.First)) {
			best = c
		}
	}
	return best
}

// Save writes the store if it changed since it was last written: to a
// temporary file beside it, then renamed over it, so a crash leaves the old one.
func (s *Store) Save() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	f := file{Version: 1, Salt: hex.EncodeToString(s.salt), Songs: make(map[string][]*candidate, len(s.songs))}
	for id, cands := range s.songs {
		f.Songs[fmt.Sprint(id)] = cands
	}
	data, err := json.Marshal(f)
	s.dirty = false
	s.mu.Unlock()
	if err == nil {
		err = writeAtomic(s.path, data)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
	return err
}

// Forget drops hourly counts that have run out, so the table only holds
// addresses that sent something in the last hour.
func (s *Store) Forget(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for a, w := range s.sent {
		if now.Sub(w.start) >= time.Hour {
			delete(s.sent, a)
		}
	}
}

// Run saves the store every `every` and forgets old hourly counts until stop
// closes, then saves once more. log gets save failures.
func (s *Store) Run(every time.Duration, stop <-chan struct{}, log func(string)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			if err := s.Save(); err != nil {
				log("song names: save failed: " + err.Error())
			}
			return
		case now := <-t.C:
			s.Forget(now)
			if err := s.Save(); err != nil {
				log("song names: save failed: " + err.Error())
			}
		}
	}
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(name, 0o644)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		os.Remove(name)
	}
	return err
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func remove(list []string, v string) []string {
	out := list[:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// sortedIDs is for tests and logs.
func (s *Store) sortedIDs() []uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]uint32, 0, len(s.songs))
	for id := range s.songs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}
