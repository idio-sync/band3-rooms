package party

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Who's told they're up, and when: once for each song, as soon as what band3
// sends has their page say so.

// notice is what a notification says, for worker.js to show.
type notice struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Tag   string `json:"tag"`            // one with the same tag replaces it
	URL   string `json:"url"`            // opens when it's tapped
	Stay  bool   `json:"stay,omitempty"` // until it's been seen, where it would go by itself
}

// target is a guest's phone that wants notifications.
type target struct {
	sub    subscription
	failed bool // its push server won't have it any more
}

const (
	// a notification later than this is no use: the song is on
	noticeFor = 3 * time.Minute
	// the longest text there's room for twice over in a notification's 4 KB,
	// however many bytes its letters take
	noticeText = 200
)

func cut(text string) string {
	if r := []rune(text); len(r) > noticeText {
		return string(r[:noticeText-1]) + "…"
	}
	return text
}

var spoken = map[string]string{"harm2": "harmony 2", "harm3": "harmony 3"}

func list(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// upNow is the part of what the pages show that says who's up.
type upNow struct {
	Up    int `json:"up"`
	Queue []struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
		Slots []struct {
			Part  string `json:"part"`
			Guest int    `json:"guest"`
			Name  string `json:"name"`
		} `json:"slots"`
	} `json:"queue"`
}

// notify tells the phones of whoever is up and hasn't been told. The lock is held.
func (s *Service) notify(p *party) {
	if len(p.push) == 0 {
		return
	}
	var now upNow
	if json.Unmarshal(p.shared, &now) != nil || now.Up == 0 {
		return
	}
	for _, e := range now.Queue {
		if e.ID != now.Up {
			continue
		}
		if p.toldOf != e.ID {
			// the host can go back to the one before, whose players know
			told := map[int]bool{}
			if p.beforeOf == e.ID {
				told = p.toldBefore
			}
			p.toldBefore, p.beforeOf = p.told, p.toldOf
			p.told, p.toldOf = told, e.ID
		}
		for token, to := range p.push {
			var mine struct {
				Me struct {
					ID int `json:"id"`
				} `json:"me"`
			}
			if to.failed || json.Unmarshal(p.guests[token].mine, &mine) != nil || mine.Me.ID == 0 {
				continue
			}
			var parts, others []string
			for _, slot := range e.Slots {
				if slot.Guest == mine.Me.ID {
					part := slot.Part
					if name, ok := spoken[part]; ok {
						part = name
					}
					parts = append(parts, part)
				} else if slot.Guest != 0 {
					others = append(others, slot.Name)
				}
			}
			if len(parts) == 0 || p.told[mine.Me.ID] {
				continue
			}
			p.told[mine.Me.ID] = true
			n := notice{
				Title: cut("You're up: " + list(parts)), Body: cut(e.Title), Tag: fmt.Sprintf("up-%d", e.ID),
				URL: "/p/" + p.code, Stay: true,
			}
			if len(others) > 0 {
				n.Body = cut(e.Title + ", with " + list(others))
			}
			go s.tell(p, token, to, n)
		}
	}
}

// tell sends a notification, and remembers when the phone can't have any.
func (s *Service) tell(p *party, token string, to *target, n notice) {
	text, _ := json.Marshal(n)
	how, status := s.push.send(to.sub, text, noticeFor, s.push.waits, s.stop, s.month.add)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch how {
	case arrived:
		s.told++
	case refused:
		s.log(fmt.Sprintf("a notification was refused (%d)", status))
		s.fail(p, token, to)
	case missed:
		s.log(fmt.Sprintf("a notification couldn't be sent (%d)", status))
	}
}

// fail has the guest's page say that its notifications have stopped. The lock is held.
func (s *Service) fail(p *party, token string, to *target) {
	if p.push[token] != to {
		return
	}
	to.failed = true
	s.freshen(p, token)
}

// freshen has a guest's page hear about something that's only theirs. The lock is held.
func (s *Service) freshen(p *party, token string) {
	if g, ok := p.guests[token]; ok {
		g.seq = p.bump(s.now())
		p.guests[token] = g
	}
}

// phonePush takes where a guest's notifications go, or that they want none. With
// hello it sends one to begin with, so a phone that can't show any is found out.
func (s *Service) phonePush(w http.ResponseWriter, r *http.Request) {
	p := s.find(w, r)
	if p == nil {
		return
	}
	var in struct {
		Me    string        `json:"me"`
		Sub   *subscription `json:"sub"`
		Hello bool          `json:"hello"`
	}
	if !s.read(w, r, 4096, &in) {
		return
	}
	device := deviceOf(r)
	if device == "" {
		s.refuse(w, http.StatusForbidden, "This page needs cookies. Turn them on and load it again.")
		return
	}
	why, status := "", http.StatusOK
	s.mu.Lock()
	_, guest := p.guests[in.Me]
	switch {
	case moved(p, r.PathValue("code"), in.Me):
		why, status = "There's no party with that code.", http.StatusNotFound
	case s.over("call "+device, s.limits.PhoneCalls, time.Minute):
		why, status = "That's a lot at once. Wait a minute.", http.StatusTooManyRequests
	case !guest:
		why, status = "Join the party first.", http.StatusForbidden
	case in.Sub != nil && !s.push.good(*in.Sub):
		why, status = "Notifications from this browser aren't supported.", http.StatusBadRequest
	}
	if why != "" {
		s.mu.Unlock()
		s.refuse(w, status, why)
		return
	}
	if in.Sub == nil {
		delete(p.push, in.Me)
		s.freshen(p, in.Me)
		s.mu.Unlock()
		s.answer(w, nil, http.StatusOK, map[string]any{"ok": true})
		return
	}
	// the phone has gone on as someone else
	for token, other := range p.push {
		if other.sub.Endpoint == in.Sub.Endpoint {
			delete(p.push, token)
		}
	}
	to := &target{sub: *in.Sub}
	p.push[in.Me] = to
	s.freshen(p, in.Me)
	url := "/p/" + p.code
	s.mu.Unlock()

	if in.Hello {
		text, _ := json.Marshal(notice{Title: "Notifications work", Body: "You'll get one like this when you're up.", Tag: "hello", URL: url})
		how, code := s.push.send(to.sub, text, noticeFor, nil, s.stop, s.month.add)
		if how != arrived {
			s.mu.Lock()
			s.log(fmt.Sprintf("a phone's first notification didn't go (%d)", code))
			s.fail(p, in.Me, to)
			s.mu.Unlock()
			why = "Your browser's notification service turned this phone down."
			if how == missed {
				why = "Your browser's notification service can't be reached right now."
			}
			s.refuse(w, http.StatusOK, why)
			return
		}
	}
	s.answer(w, nil, http.StatusOK, map[string]any{"ok": true})
}
