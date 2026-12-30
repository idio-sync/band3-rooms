package reports

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Limits on what's taken and passed on.
type Limits struct {
	PerDay     int   // reports one address may send in 24 hours
	QueueBytes int64 // waiting on disk
	MonthBytes int64 // sent to GitHub in a month
}

// DefaultLimits keep a small VM's disk and its month's traffic within what it
// has for free.
func DefaultLimits() Limits {
	return Limits{PerDay: 5, QueueBytes: 500_000_000, MonthBytes: 250_000_000}
}

// Service takes reports and passes them on.
type Service struct {
	github *GitHub
	queue  *queue
	limits Limits
	log    func(string)
	now    func() time.Time

	// one send at a time in Run, and a nudge when a report comes in
	wake chan struct{}
	// uploads read at once, so they can't use up the memory
	reading chan struct{}
	// signatures still have to be read back from the issues
	rebuild bool

	mu      sync.Mutex
	senders map[netip.Prefix][]time.Time
	refused map[string]int64
}

// Open starts a service on what's in dir from before.
func Open(dir string, github *GitHub, limits Limits, log func(string)) (*Service, error) {
	q, fresh, err := openQueue(dir)
	if err != nil {
		return nil, err
	}
	return &Service{
		github: github, queue: q, limits: limits, log: log, now: time.Now,
		wake: make(chan struct{}, 1), reading: make(chan struct{}, 4), rebuild: fresh,
		senders: map[netip.Prefix][]time.Time{}, refused: map[string]int64{},
	}, nil
}

// Waiting is how many reports GitHub doesn't have yet.
func (s *Service) Waiting() int { return len(s.queue.list()) }

// Handler answers POST /reports, which Caddy passes on from outside, and GET
// /stats, which it doesn't.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /reports", s.take)
	mux.HandleFunc("GET /stats", s.stats)
	return mux
}

// sender is who sent a request: the address Caddy, on this machine, says it had it
// from, which it adds last. IPv6 homes have a /64 each.
func sender(r *http.Request) netip.Prefix {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Prefix{}
	}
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

func (s *Service) refuse(w http.ResponseWriter, status int, why, message string) {
	s.mu.Lock()
	s.refused[why]++
	s.mu.Unlock()
	answer(w, status, map[string]string{"error": message})
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Service) take(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > MaxZip {
		s.refuse(w, http.StatusRequestEntityTooLarge, "too big", "The report is too big.")
		return
	}
	select {
	case s.reading <- struct{}{}:
		defer func() { <-s.reading }()
	case <-time.After(10 * time.Second):
		s.refuse(w, http.StatusServiceUnavailable, "busy", "The server is busy. Try again in a minute.")
		return
	case <-r.Context().Done():
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxZip))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.refuse(w, http.StatusRequestEntityTooLarge, "too big", "The report is too big.")
		} else {
			s.refuse(w, http.StatusBadRequest, "cut short", "The report didn't arrive whole.")
		}
		return
	}
	report, err := Parse(data)
	if err != nil {
		s.log("refused a report: " + err.Error())
		s.refuse(w, http.StatusBadRequest, "malformed", "The server can't read this report. band3 may need an update.")
		return
	}
	// sent again because the answer to the first didn't arrive
	if number, ok := s.queue.numberOf(report.ID); ok {
		answer(w, http.StatusAccepted, map[string]string{"number": number})
		return
	}
	from := sender(r)
	if !s.allow(from) {
		s.refuse(w, http.StatusTooManyRequests, "too many", "That's the most reports it takes from one place in a day.")
		return
	}
	number, err := s.queue.add(report.ID, data, s.now(), s.limits.QueueBytes, newNumber)
	if err != nil {
		s.disallow(from)
		if errors.Is(err, errFull) {
			s.refuse(w, http.StatusServiceUnavailable, "full", "The server has all the reports it can hold.")
			return
		}
		s.log("couldn't keep a report: " + err.Error())
		s.refuse(w, http.StatusInternalServerError, "disk", "The server couldn't keep the report.")
		return
	}
	s.log("report " + number + " taken")
	answer(w, http.StatusAccepted, map[string]string{"number": number})
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// allow counts a report against its sender's day. Kept in memory only.
func (s *Service) allow(from netip.Prefix) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	day := s.now().Add(-24 * time.Hour)
	if len(s.senders) > 10000 {
		for p, times := range s.senders {
			if times[len(times)-1].Before(day) {
				delete(s.senders, p)
			}
		}
	}
	times := s.senders[from]
	for len(times) > 0 && times[0].Before(day) {
		times = times[1:]
	}
	if len(times) >= s.limits.PerDay {
		s.senders[from] = times
		return false
	}
	s.senders[from] = append(times, s.now())
	return true
}

func (s *Service) disallow(from netip.Prefix) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if times := s.senders[from]; len(times) > 1 {
		s.senders[from] = times[:len(times)-1]
	} else {
		delete(s.senders, from)
	}
}

// newNumber is what a player quotes: six characters none of which looks like
// another.
func newNumber() string {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32, so a byte's low bits do
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = letters[b[i]%32]
	}
	return string(b)
}

type stats struct {
	Accepted     int64            `json:"accepted"`
	Refused      map[string]int64 `json:"refused_since_start"`
	Waiting      int              `json:"waiting"`
	WaitingBytes int64            `json:"waiting_bytes"`
	OldestHours  float64          `json:"oldest_hours"`
	Month        string           `json:"month"`
	SentBytes    int64            `json:"sent_bytes"`
}

func (s *Service) stats(w http.ResponseWriter, _ *http.Request) {
	out := stats{Refused: map[string]int64{}, WaitingBytes: s.queue.size()}
	if list := s.queue.list(); len(list) > 0 {
		out.Waiting = len(list)
		out.OldestHours = s.now().Sub(list[0].Received).Hours()
	}
	s.queue.look(func(st *state) { out.Accepted, out.Month, out.SentBytes = st.Accepted, st.Month, st.Sent })
	s.mu.Lock()
	for why, n := range s.refused {
		out.Refused[why] = n
	}
	s.mu.Unlock()
	answer(w, http.StatusOK, out)
}

// Run passes reports on until ctx is done.
func (s *Service) Run(ctx context.Context) {
	for {
		wait := s.pass(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(wait):
		}
	}
}
