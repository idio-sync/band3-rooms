// Package party passes a band3 party's guest page on to phones anywhere: band3
// connects out to it and sends what the page shows, phones wait for changes and
// send what their guests ask for, and band3 answers. band3 keeps the queue and
// decides everything. Parties are in memory only, and gone when they're over.
package party

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// Limits on what's kept and passed on.
type Limits struct {
	Parties      int           // at once
	Phones       int           // open pages in a party
	Guests       int           // in what band3 sends
	PhoneCalls   int           // things one phone may ask for in a minute
	PhoneWaits   int           // times one phone may ask for changes in a minute
	AddressCalls int           // requests from one address in a minute: a whole party can share one, and every change brings all its phones back
	WrongCodes   int           // from one address in WrongFor, before it's kept waiting as long
	WrongFor     time.Duration //
	SongBytes    int           // the song list, before compression
	StateBytes   int           // everything else band3 sends at once
	MonthBytes   int64         // sent in a month, before no new party is taken
	Gone         time.Duration // band3 silent for this long, the page says so
	Forget       time.Duration // and for this long, the party is over
	Hold         time.Duration // how long a request waits for something to say
	PhoneGap     time.Duration // a phone that asked this long ago still has the page open
	Answer       time.Duration // how long band3 has to answer a guest
}

// DefaultLimits keep a small VM's memory and month's traffic within reason.
func DefaultLimits() Limits {
	return Limits{
		Parties: 25, Phones: 100, Guests: 200, PhoneCalls: 30, PhoneWaits: 120, AddressCalls: 6000,
		WrongCodes: 20, WrongFor: 10 * time.Minute, SongBytes: 4_000_000, StateBytes: 1_000_000,
		MonthBytes: 1_000_000_000, Gone: 20 * time.Second, Forget: 15 * time.Minute,
		Hold: 50 * time.Second, PhoneGap: 5 * time.Second, Answer: 10 * time.Second,
	}
}

// Version is the protocol's, which band3 names when it opens a party. A band3
// from before a change keeps working: raise it only for one that can't.
const Version = 1

// guest is what one guest's page has beside what everyone's does.
type guest struct {
	mine json.RawMessage
	seq  int64
}

// call is something a guest asked for, on its way to band3.
type call struct {
	ID     uint64 `json:"id"`
	Device string `json:"device"`
	Body   string `json:"body"` // JSON, for band3 to read as it does its own page's
}

type party struct {
	code   string
	old    []string // codes it had before, which lead guests to this one
	secret [32]byte // the hash of it

	shared   json.RawMessage
	sharedAt time.Time // the song's position is as of then
	seq      int64     // of shared, and of who's in guests
	guests   map[string]guest
	songs    []byte // gzipped
	songsID  string

	changed chan struct{} // closed when any of that changes, and made anew

	calls   []call
	asked   chan struct{} // a nudge when there's a call, or it's woken
	woken   bool          // band3's wait is to end
	answers map[uint64]chan json.RawMessage
	nextID  uint64

	hosting int       // requests band3 has waiting
	seen    time.Time // band3, last
	away    bool

	phones map[string]*phone // open pages, by device

	push       map[string]*target // who wants notifications, by their phone's token
	told       map[int]bool       // guests who know they're up, for the song toldOf
	toldOf     int
	toldBefore map[int]bool // and for the one before it
	beforeOf   int
}

// phone is a device with the page open. After every change it's gone for a
// moment, until it asks again.
type phone struct {
	waiting int
	last    time.Time // it stopped
}

// open is how many phones have the page open. The lock is held.
func (p *party) open(now time.Time, gap time.Duration) int {
	for device, one := range p.phones {
		if one.waiting == 0 && now.Sub(one.last) > gap {
			delete(p.phones, device)
		}
	}
	return len(p.phones)
}

// ask nudges band3's waiting request. The lock is held.
func (p *party) ask() {
	select {
	case p.asked <- struct{}{}:
	default:
	}
}

// bump makes a change known: what it returns is above every number before it,
// also those from before a restart, so a page never waits for one it's past.
func (p *party) bump(now time.Time) int64 {
	last := p.seq
	for _, g := range p.guests {
		last = max(last, g.seq)
	}
	close(p.changed)
	p.changed = make(chan struct{})
	return max(last+1, now.UnixMilli())
}

// Service is the parties there are.
type Service struct {
	limits Limits
	keys   [][32]byte // hashes; with any, only a band3 that has one can open a party
	log    func(string)
	now    func() time.Time
	month  *month
	pages  *pages
	push   *pusher

	mu      sync.Mutex
	parties map[string]*party // by code, the old ones too
	ended   map[string]time.Time
	rates   map[string]*window
	told    int // notifications sent
	stop    chan struct{}
}

// New makes a service. keys, when there are any, are what band3 has to know to
// open a party; the files keep the month's traffic and the key notifications are
// signed with over a restart ("" for not). contact is a URL or mailto: that says
// whose server it is to the browser makers' push servers.
func New(limits Limits, keys []string, monthFile, pushKeyFile, contact string, log func(string)) (*Service, error) {
	push, err := newPusher(pushKeyFile, contact)
	if err != nil {
		return nil, err
	}
	pages, err := loadPages(push.public)
	if err != nil {
		return nil, err
	}
	s := &Service{
		limits: limits, log: log, now: time.Now, month: openMonth(monthFile), pages: pages, push: push,
		parties: map[string]*party{}, ended: map[string]time.Time{}, rates: map[string]*window{},
		stop: make(chan struct{}),
	}
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" {
			s.keys = append(s.keys, sha256.Sum256([]byte(k)))
		}
	}
	return s, nil
}

// Handler answers everything under /p/, which Caddy passes on, and GET /stats,
// which it doesn't.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /p/api/host/open", s.hostOpen)
	mux.HandleFunc("POST /p/api/host/state", s.host(s.hostState))
	mux.HandleFunc("POST /p/api/host/songs", s.host(s.hostSongs))
	mux.HandleFunc("POST /p/api/host/next", s.host(s.hostNext))
	mux.HandleFunc("POST /p/api/host/wake", s.host(s.hostWake))
	mux.HandleFunc("POST /p/api/host/close", s.host(s.hostClose))
	mux.HandleFunc("POST /p/api/{code}/wait", s.phoneWait)
	mux.HandleFunc("POST /p/api/{code}/call", s.phoneCall)
	mux.HandleFunc("POST /p/api/{code}/push", s.phonePush)
	mux.HandleFunc("GET /p/api/{code}/songs", s.phoneSongs)
	for name := range s.pages.own {
		mux.HandleFunc("GET /p/"+name, s.pages.ours(name, s.month))
	}
	mux.HandleFunc("GET /p/assets/{name}", s.pages.asset(s.month))
	mux.HandleFunc("GET /p/{$}", s.page)
	mux.HandleFunc("GET /p/{code}", s.page)
	mux.HandleFunc("GET /p", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/p/", http.StatusFound) })
	mux.HandleFunc("GET /stats", s.stats)
	return mux
}

// Run forgets parties band3 has left, until ctx is done.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(max(min(s.limits.Gone/4, 5*time.Second), 10*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			s.month.save()
			return
		case <-tick.C:
			s.tidy()
		}
	}
}

// Stop lets every request that's waiting go, for a shutdown.
func (s *Service) Stop() { close(s.stop) }

func (s *Service) tidy() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for code, p := range s.parties {
		if code != p.code || p.hosting > 0 {
			continue
		}
		silent := now.Sub(p.seen)
		if silent > s.limits.Forget {
			s.end(p, "band3 has been gone")
		} else if silent > s.limits.Gone && !p.away {
			p.away = true
			p.seq = p.bump(now)
		}
	}
	for code, at := range s.ended {
		if now.Sub(at) > 24*time.Hour {
			delete(s.ended, code)
		}
	}
	for who, w := range s.rates {
		if now.Sub(w.from) > w.length {
			delete(s.rates, who)
		}
	}
	s.month.save()
}

// end forgets a party. The lock is held.
func (s *Service) end(p *party, why string) {
	for _, code := range append(p.old, p.code) {
		delete(s.parties, code)
		s.ended[code] = s.now()
	}
	close(p.changed)
	p.changed = make(chan struct{})
	for id, a := range p.answers {
		close(a)
		delete(p.answers, id)
	}
	s.log(fmt.Sprintf("a party ended: %s; %d left", why, s.count()))
}

func (s *Service) count() int {
	n := 0
	for code, p := range s.parties {
		if code == p.code {
			n++
		}
	}
	return n
}

// ---- how often

// window counts something over a while, starting anew after it.
type window struct {
	from   time.Time
	length time.Duration
	n      int
}

// over counts one more for who, and is whether that's too many. The lock is held.
func (s *Service) over(who string, most int, length time.Duration) bool {
	w := s.rates[who]
	if w == nil || s.now().Sub(w.from) > length {
		w = &window{from: s.now(), length: length}
		s.rates[who] = w
	}
	w.n++
	return w.n > most
}

// find is the party a phone's code is for. It answers for the ones there aren't,
// and for anyone guessing.
func (s *Service) find(w http.ResponseWriter, r *http.Request) *party {
	from := sender(r).String()
	code := strings.ToUpper(r.PathValue("code"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over("address "+from, s.limits.AddressCalls, time.Minute) {
		s.refuse(w, http.StatusTooManyRequests, "Too many requests. Try again in a minute.")
		return nil
	}
	wrong := s.rates["wrong "+from]
	if wrong != nil && wrong.n >= s.limits.WrongCodes && s.now().Sub(wrong.from) <= wrong.length {
		s.refuse(w, http.StatusTooManyRequests, "Too many wrong codes. Try again in 10 minutes.")
		return nil
	}
	p := s.parties[code]
	if p == nil {
		// last night's code, still open on someone's phone, isn't a guess
		if _, was := s.ended[code]; !was {
			s.over("wrong "+from, s.limits.WrongCodes, s.limits.WrongFor)
		}
		s.refuse(w, http.StatusNotFound, "There's no party with that code.")
	}
	return p
}

// ---- answers

func (s *Service) refuse(w http.ResponseWriter, status int, why string) {
	s.answer(w, nil, status, map[string]any{"ok": false, "error": why})
}

// answer sends body as JSON, gzipped for a phone that takes it: r is nil for one
// too short to be worth it.
func (s *Service) answer(w http.ResponseWriter, r *http.Request, status int, body any) {
	text, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	if r != nil && len(text) > 600 && takesGzip(r) {
		h.Set("Content-Encoding", "gzip")
		text = compress(text)
	}
	w.WriteHeader(status)
	n, _ := w.Write(text)
	s.month.add(n)
}

// read is the request's JSON. It has to say it is JSON: another site's page
// can't without the browser asking first, which this says no to.
func (s *Service) read(w http.ResponseWriter, r *http.Request, most int, into any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		s.refuse(w, http.StatusUnsupportedMediaType, "Send the request as JSON.")
		return false
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(most)))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			s.refuse(w, http.StatusRequestEntityTooLarge, "That's too much at once.")
		} else {
			s.refuse(w, http.StatusBadRequest, "The request didn't arrive whole.")
		}
		return false
	}
	if json.Unmarshal(data, into) != nil {
		s.refuse(w, http.StatusBadRequest, "Send the request as JSON.")
		return false
	}
	return true
}

// ---- band3

func bearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || len(token) < 32 || len(token) > 200 {
		return ""
	}
	return token
}

func same(a, b [32]byte) bool { return subtle.ConstantTimeCompare(a[:], b[:]) == 1 }

// hostOpen starts band3's party, or takes it up again: after a restart of either,
// or with a new code.
func (s *Service) hostOpen(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Version  int    `json:"v"`
		Code     string `json:"code"`
		Replaces string `json:"replaces"`
		Key      string `json:"key"`
	}
	secret := bearer(r)
	if secret == "" {
		s.refuse(w, http.StatusUnauthorized, "The party's secret is missing.")
		return
	}
	if !s.read(w, r, 4096, &in) {
		return
	}
	if in.Version > Version {
		s.refuse(w, http.StatusBadRequest, "This band3 is newer than the server.")
		return
	}
	if !goodCode(in.Code) {
		s.refuse(w, http.StatusBadRequest, "That isn't a party code.")
		return
	}
	hash := sha256.Sum256([]byte(secret))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over("open "+sender(r).String(), 60, 10*time.Minute) {
		s.refuse(w, http.StatusTooManyRequests, "Too many tries. Wait 10 minutes.")
		return
	}
	if len(s.keys) > 0 {
		key := sha256.Sum256([]byte(in.Key))
		if !slices.ContainsFunc(s.keys, func(k [32]byte) bool { return same(k, key) }) {
			s.refuse(w, http.StatusForbidden, "This server is only open to people with an access key.")
			return
		}
	}
	p := s.parties[in.Code]
	if p != nil && (p.code != in.Code || !same(p.secret, hash)) {
		s.refuse(w, http.StatusConflict, "That code is taken.")
		return
	}
	if p == nil {
		if was := s.parties[in.Replaces]; was != nil && was.code == in.Replaces && same(was.secret, hash) {
			// a new code: guests who are in come along, through the old one
			p = was
			p.old = append(p.old, p.code)
			if len(p.old) > 20 {
				delete(s.parties, p.old[0])
				p.old = p.old[1:]
			}
			p.code = in.Code
			s.parties[in.Code] = p
		}
	}
	if p == nil {
		if s.month.over(s.limits.MonthBytes) {
			s.refuse(w, http.StatusServiceUnavailable, "The server has sent all it can this month.")
			return
		}
		if s.count() >= s.limits.Parties {
			s.refuse(w, http.StatusServiceUnavailable, "The server has all the parties it can hold. Try again later.")
			return
		}
		p = &party{
			code: in.Code, secret: hash, guests: map[string]guest{}, changed: make(chan struct{}),
			asked: make(chan struct{}, 1), answers: map[uint64]chan json.RawMessage{}, phones: map[string]*phone{}, push: map[string]*target{},
		}
		s.parties[in.Code] = p
		delete(s.ended, in.Code)
		s.log(fmt.Sprintf("a party began; %d now", s.count()))
	}
	p.seen, p.away = s.now(), false
	p.seq = p.bump(s.now())
	s.answer(w, nil, http.StatusOK, map[string]any{"ok": true, "songs": p.songsID, "state": p.shared != nil})
}

// host finds the party a request of band3's is about, and proves it's band3's.
func (s *Service) host(then func(http.ResponseWriter, *http.Request, *party)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hash := sha256.Sum256([]byte(bearer(r)))
		s.mu.Lock()
		p := s.parties[r.Header.Get("X-Party")]
		ok := p != nil && p.code == r.Header.Get("X-Party") && same(p.secret, hash)
		if ok {
			p.seen = s.now()
			if p.away {
				p.away = false
				p.seq = p.bump(s.now())
			}
		}
		s.mu.Unlock()
		if !ok {
			// band3 opens it again
			s.refuse(w, http.StatusNotFound, "There's no such party.")
			return
		}
		then(w, r, p)
	}
}

// hostState takes what the pages show: everyone's part, when it has changed, and
// each guest's own, by their phone's token.
func (s *Service) hostState(w http.ResponseWriter, r *http.Request, p *party) {
	var in struct {
		Shared json.RawMessage            `json:"shared"`
		Guests map[string]json.RawMessage `json:"guests"`
	}
	if !s.read(w, r, s.limits.StateBytes, &in) {
		return
	}
	if len(in.Guests) > s.limits.Guests {
		s.refuse(w, http.StatusRequestEntityTooLarge, "That's too many guests.")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := p.bump(s.now())
	if len(in.Shared) > 0 && string(in.Shared) != "null" {
		p.shared, p.sharedAt, p.seq = in.Shared, s.now(), next
	}
	if in.Guests != nil {
		for token := range p.guests {
			if _, still := in.Guests[token]; !still {
				// their page has to hear it's no longer theirs
				p.seq = next
				delete(p.push, token)
			}
		}
		was := p.guests
		p.guests = make(map[string]guest, len(in.Guests))
		for token, mine := range in.Guests {
			g, had := was[token]
			if !had || string(g.mine) != string(mine) {
				g = guest{mine: mine, seq: next}
			}
			p.guests[token] = g
		}
	}
	s.notify(p)
	s.answer(w, nil, http.StatusOK, map[string]any{"ok": true, "phones": p.open(s.now(), s.limits.PhoneGap)})
}

func (s *Service) hostSongs(w http.ResponseWriter, r *http.Request, p *party) {
	id := r.Header.Get("X-Songs")
	if len(id) < 1 || len(id) > 64 {
		s.refuse(w, http.StatusBadRequest, "The song list has no ID.")
		return
	}
	var songs json.RawMessage
	if !s.read(w, r, s.limits.SongBytes, &songs) {
		return
	}
	small := compress(songs)
	s.mu.Lock()
	p.songs, p.songsID = small, id
	s.mu.Unlock()
	s.answer(w, nil, http.StatusOK, map[string]any{"ok": true})
}

// hostNext takes band3's answers to guests, then waits for the next of them to
// ask for something.
func (s *Service) hostNext(w http.ResponseWriter, r *http.Request, p *party) {
	var in struct {
		Answers []struct {
			ID    uint64          `json:"id"`
			Reply json.RawMessage `json:"reply"`
		} `json:"answers"`
		WaitS int `json:"wait_s"` // how long to wait at most
	}
	if !s.read(w, r, s.limits.StateBytes, &in) {
		return
	}
	s.mu.Lock()
	for _, a := range in.Answers {
		if to := p.answers[a.ID]; to != nil {
			to <- a.Reply // has room for the one
			delete(p.answers, a.ID)
		}
	}
	p.hosting++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		p.hosting--
		p.seen = s.now()
		s.mu.Unlock()
	}()

	most := s.limits.Hold
	if in.WaitS > 0 {
		most = min(most, time.Duration(in.WaitS)*time.Second)
	}
	hold := time.NewTimer(most)
	defer hold.Stop()
	for waiting := true; ; {
		s.mu.Lock()
		calls, phones := p.calls, p.open(s.now(), s.limits.PhoneGap)
		p.calls = nil
		over, woken := s.parties[p.code] != p, p.woken
		p.woken = false
		s.mu.Unlock()
		if over {
			s.refuse(w, http.StatusNotFound, "There's no such party.")
			return
		}
		if len(calls) > 0 || woken || !waiting {
			if calls == nil {
				calls = []call{}
			}
			s.answer(w, nil, http.StatusOK, map[string]any{"ok": true, "calls": calls, "phones": phones})
			return
		}
		select {
		case <-p.asked:
		case <-hold.C:
			waiting = false
		case <-s.stop:
			waiting = false
		case <-r.Context().Done():
			return
		}
	}
}

// hostWake ends band3's wait for calls, or its next one: it has something else
// to do, such as opening with a new code.
func (s *Service) hostWake(w http.ResponseWriter, _ *http.Request, p *party) {
	s.mu.Lock()
	p.woken = true
	p.ask()
	s.mu.Unlock()
	s.answer(w, nil, http.StatusOK, map[string]any{"ok": true})
}

func (s *Service) hostClose(w http.ResponseWriter, _ *http.Request, p *party) {
	s.mu.Lock()
	if s.parties[p.code] == p {
		s.end(p, "the host ended it")
	}
	s.mu.Unlock()
	s.answer(w, nil, http.StatusOK, map[string]any{"ok": true})
}

// ---- phones

// view is what a page draws. Without Shared nothing has changed.
type view struct {
	OK     bool            `json:"ok"`
	Error  string          `json:"error,omitempty"`
	Token  string          `json:"token,omitempty"`
	Seq    int64           `json:"seq"`
	Age    int64           `json:"age"` // ms since band3 said it, for the song's position
	Away   bool            `json:"away"`
	Code   string          `json:"code"`
	Push   string          `json:"push,omitempty"` // "on", or "failed"
	Shared json.RawMessage `json:"shared,omitempty"`
	Mine   json.RawMessage `json:"mine,omitempty"`
}

// look is the party as the phone with this token sees it. The lock is held.
func (s *Service) look(p *party, token string) view {
	g := p.guests[token]
	v := view{OK: true, Seq: max(p.seq, g.seq), Away: p.away, Code: p.code, Shared: p.shared, Mine: g.mine}
	if to := p.push[token]; to != nil {
		v.Push = "on"
		if to.failed {
			v.Push = "failed"
		}
	}
	if !p.sharedAt.IsZero() {
		v.Age = s.now().Sub(p.sharedAt).Milliseconds()
	}
	return v
}

// moved is whether a phone came by a code the party no longer has. Only its
// guests hear the new one: it's changed to be rid of someone.
func moved(p *party, code, token string) bool {
	_, in := p.guests[token]
	return p.code != strings.ToUpper(code) && (token == "" || !in)
}

// phoneWait answers when there's something newer than the page has.
func (s *Service) phoneWait(w http.ResponseWriter, r *http.Request) {
	p := s.find(w, r)
	if p == nil {
		return
	}
	var in struct {
		Me    string `json:"me"`
		Since int64  `json:"since"`
	}
	if !s.read(w, r, 4096, &in) {
		return
	}
	device := deviceOf(r)
	if device == "" {
		s.refuse(w, http.StatusForbidden, "This page needs cookies. Turn them on and load it again.")
		return
	}
	s.mu.Lock()
	switch {
	case moved(p, r.PathValue("code"), in.Me):
		s.refuse(w, http.StatusNotFound, "There's no party with that code.")
	case s.over("wait "+device, s.limits.PhoneWaits, time.Minute):
		s.refuse(w, http.StatusTooManyRequests, "Too many requests. Try again in a minute.")
	case p.phones[device] == nil && p.open(s.now(), s.limits.PhoneGap) >= s.limits.Phones:
		s.refuse(w, http.StatusServiceUnavailable, "The party's page has all the phones it can take.")
	default:
		if p.phones[device] == nil {
			p.phones[device] = &phone{}
		}
		one := p.phones[device]
		one.waiting++
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			one.waiting--
			one.last = s.now()
			s.mu.Unlock()
		}()
		s.waitFor(w, r, p, r.PathValue("code"), in.Me, in.Since)
		return
	}
	s.mu.Unlock()
}

func (s *Service) waitFor(w http.ResponseWriter, r *http.Request, p *party, code, me string, since int64) {
	hold := time.NewTimer(s.limits.Hold)
	defer hold.Stop()
	for {
		s.mu.Lock()
		v, changed, over := s.look(p, me), p.changed, s.parties[p.code] != p || moved(p, code, me)
		s.mu.Unlock()
		if over {
			s.refuse(w, http.StatusNotFound, "The party is over.")
			return
		}
		if v.Seq > since && v.Shared != nil {
			s.answer(w, r, http.StatusOK, v)
			return
		}
		select {
		case <-changed:
			continue
		case <-hold.C:
		case <-s.stop:
		case <-r.Context().Done():
			return
		}
		v.Shared, v.Mine, v.Seq = nil, nil, since
		s.answer(w, r, http.StatusOK, v)
		return
	}
}

// What a guest may ask of band3, and the words that go with it. Nothing else
// gets through, whatever the page sends: a host's things are done on the PC's
// own network.
var (
	guestCalls = []string{"join", "add", "signup", "leave", "remove", "seen_notes"}
	guestWords = []string{"do", "me", "name", "song", "parts", "part", "entry", "difficulty"}
)

func (s *Service) phoneCall(w http.ResponseWriter, r *http.Request) {
	p := s.find(w, r)
	if p == nil {
		return
	}
	var in map[string]json.RawMessage
	if !s.read(w, r, 4096, &in) {
		return
	}
	device := deviceOf(r)
	if device == "" {
		s.refuse(w, http.StatusForbidden, "This page needs cookies. Turn them on and load it again.")
		return
	}
	var what, me string
	_ = json.Unmarshal(in["do"], &what)
	_ = json.Unmarshal(in["me"], &me)
	if !slices.Contains(guestCalls, what) {
		s.refuse(w, http.StatusForbidden, "Only the host can do that, on the party's Wi-Fi.")
		return
	}
	for word := range in {
		if !slices.Contains(guestWords, word) {
			delete(in, word)
		}
	}
	body, _ := json.Marshal(in)

	s.mu.Lock()
	why, status := "", http.StatusOK
	switch {
	case moved(p, r.PathValue("code"), me):
		why, status = "There's no party with that code.", http.StatusNotFound
	case s.over("call "+device, s.limits.PhoneCalls, time.Minute):
		why, status = "That's a lot at once. Wait a minute.", http.StatusTooManyRequests
	case p.away:
		why = "The game isn't running right now. Try again in a bit."
	case len(p.calls) >= 200:
		why = "The game is busy. Try again."
	}
	if why != "" {
		s.refuse(w, status, why)
		s.mu.Unlock()
		return
	}
	p.nextID++
	id, answer := p.nextID, make(chan json.RawMessage, 1)
	p.answers[id] = answer
	p.calls = append(p.calls, call{ID: id, Device: device, Body: string(body)})
	p.ask()
	s.mu.Unlock()

	late := time.NewTimer(s.limits.Answer)
	defer late.Stop()
	select {
	case raw := <-answer:
		var reply struct {
			OK    bool   `json:"ok"`
			Error string `json:"error"`
			Token string `json:"token"`
		}
		if raw != nil && json.Unmarshal(raw, &reply) == nil {
			if reply.Token != "" {
				me = reply.Token
			}
			s.mu.Lock()
			v := s.look(p, me)
			s.mu.Unlock()
			v.OK, v.Error, v.Token = reply.OK, reply.Error, reply.Token
			s.answer(w, r, http.StatusOK, v)
			return
		}
	case <-late.C:
	case <-s.stop:
	case <-r.Context().Done():
	}
	s.mu.Lock()
	delete(p.answers, id)
	p.calls = slices.DeleteFunc(p.calls, func(c call) bool { return c.ID == id })
	s.mu.Unlock()
	s.refuse(w, http.StatusOK, "The game didn't answer. Try again.")
}

func (s *Service) phoneSongs(w http.ResponseWriter, r *http.Request) {
	p := s.find(w, r)
	if p == nil {
		return
	}
	s.mu.Lock()
	songs, id := p.songs, p.songsID
	s.mu.Unlock()
	if songs == nil || id != r.URL.Query().Get("v") {
		s.refuse(w, http.StatusNotFound, "The song list isn't here yet.")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "private, max-age=86400, immutable")
	h.Set("X-Content-Type-Options", "nosniff")
	if takesGzip(r) {
		h.Set("Content-Encoding", "gzip")
	} else {
		songs = expand(songs)
	}
	n, _ := w.Write(songs)
	s.month.add(n)
}

// stats, for whoever runs the server. No codes: they're keys.
func (s *Service) stats(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	phones, guests := 0, 0
	for code, p := range s.parties {
		if code == p.code {
			phones += p.open(s.now(), s.limits.PhoneGap)
			guests += len(p.guests)
		}
	}
	out := map[string]any{"parties": s.count(), "phones": phones, "guests": guests, "notified": s.told}
	s.mu.Unlock()
	out["month"], out["sent_bytes"] = s.month.look()
	text, _ := json.Marshal(out)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(append(text, '\n'))
}

// ---- who's asking

// sender is who sent a request: the address Caddy, on this machine, says it had
// it from, which it adds last. IPv6 homes have a /64 each.
func sender(r *http.Request) netip.Prefix {
	at, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Prefix{}
	}
	addr := at.Addr()
	if addr.Unmap().IsLoopback() {
		if all := r.Header.Values("X-Forwarded-For"); len(all) > 0 {
			parts := strings.Split(all[len(all)-1], ",")
			if a, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1])); err == nil {
				addr = a
			}
		}
	}
	addr = addr.Unmap().WithZone("")
	bits := 32
	if addr.Is6() {
		bits = 64
	}
	p, _ := addr.Prefix(bits)
	return p
}

const (
	codeLetters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // none looks like another
	codeLength  = 8
)

func goodCode(code string) bool {
	return len(code) == codeLength && strings.Trim(code, codeLetters) == ""
}
