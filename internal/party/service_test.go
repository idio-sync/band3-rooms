package party

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	secret = "0123456789abcdef0123456789abcdef"
	code   = "ABCDEFGH"
)

type rig struct {
	t   *testing.T
	s   *Service
	web *httptest.Server
}

func quick() Limits {
	l := DefaultLimits()
	l.PhoneGap = 80 * time.Millisecond
	l.Hold, l.Answer, l.Gone, l.Forget = 150*time.Millisecond, 300*time.Millisecond, 200*time.Millisecond, 600*time.Millisecond
	return l
}

func newRig(t *testing.T, l Limits, keys ...string) *rig {
	t.Helper()
	s, err := New(l, keys, "", "", "https://example.com", func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	web := httptest.NewServer(s.Handler())
	t.Cleanup(func() { s.Stop(); web.Close(); cancel(); <-done })
	return &rig{t, s, web}
}

type reply struct {
	status int
	body   map[string]any
	text   string
}

func (r *rig) send(method, path, body string, headers ...string) reply {
	r.t.Helper()
	req, _ := http.NewRequest(method, r.web.URL+path, strings.NewReader(body))
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Error(err)
		return reply{}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	out := reply{status: resp.StatusCode, text: string(data)}
	_ = json.Unmarshal(data, &out.body)
	return out
}

func (r *rig) host(what, body string) reply {
	r.t.Helper()
	return r.send("POST", "/p/api/host/"+what, body, "Authorization", "Bearer "+secret, "X-Party", code, "X-Songs", "s1")
}

func (r *rig) open() {
	r.t.Helper()
	if got := r.host("open", `{"v":1,"code":"`+code+`"}`); got.status != 200 {
		r.t.Fatalf("open: %d %s", got.status, got.text)
	}
}

func device(n int) string { return fmt.Sprintf("%032x", n+1) }

func (r *rig) phone(n int, what, body string, headers ...string) reply {
	r.t.Helper()
	return r.send("POST", "/p/api/"+code+"/"+what, body, append([]string{"Cookie", deviceCookie + "=" + device(n)}, headers...)...)
}

func (r reply) seq() int64 { n, _ := r.body["seq"].(float64); return int64(n) }

func TestAPartyFromOpeningToEnding(t *testing.T) {
	r := newRig(t, quick())
	if got := r.phone(0, "wait", `{}`); got.status != 404 {
		t.Errorf("before it's open: %d", got.status)
	}
	r.open()
	r.host("state", `{"shared":{"queue":[1]},"guests":{"tok":{"me":{"name":"Ann"}}}}`)

	// someone new sees everyone's part, a guest their own as well
	first := r.phone(0, "wait", `{"me":"","since":0}`)
	if first.body["shared"] == nil || first.body["mine"] != nil {
		t.Errorf("a new phone got %s", first.text)
	}
	ann := r.phone(1, "wait", `{"me":"tok"}`)
	if !strings.Contains(ann.text, `"name":"Ann"`) {
		t.Errorf("Ann got %s", ann.text)
	}

	// nothing new: it waits, then says so in few bytes
	began := time.Now()
	idle := r.phone(0, "wait", fmt.Sprintf(`{"since":%d}`, first.seq()))
	if idle.body["shared"] != nil || time.Since(began) < 100*time.Millisecond || len(idle.text) > 120 {
		t.Errorf("with nothing new after %v: %s", time.Since(began), idle.text)
	}

	// a change to one guest's part reaches them, and not the others
	r.host("state", `{"guests":{"tok":{"me":{"name":"Anna"}}}}`)
	if got := r.phone(1, "wait", fmt.Sprintf(`{"me":"tok","since":%d}`, ann.seq())); !strings.Contains(got.text, "Anna") {
		t.Errorf("Ann didn't hear: %s", got.text)
	}
	if got := r.phone(0, "wait", fmt.Sprintf(`{"since":%d}`, first.seq())); got.body["shared"] != nil {
		t.Errorf("someone else heard: %s", got.text)
	}
	// a guest who is no longer one hears that
	r.host("state", `{"guests":{}}`)
	if got := r.phone(1, "wait", fmt.Sprintf(`{"me":"tok","since":%d}`, ann.seq()+1)); got.body["shared"] == nil || got.body["mine"] != nil {
		t.Errorf("a guest let go got %s", got.text)
	}

	r.host("close", `{}`)
	if got := r.phone(0, "wait", `{}`); got.status != 404 {
		t.Errorf("after it's closed: %d", got.status)
	}
	if got := r.host("next", `{}`); got.status != 404 {
		t.Errorf("band3, after it's closed: %d", got.status)
	}
}

func TestAWaitingPhoneHearsAtOnce(t *testing.T) {
	l := quick()
	l.Hold = 5 * time.Second
	r := newRig(t, l)
	r.open()
	r.host("state", `{"shared":{"n":1}}`)
	at := r.phone(0, "wait", `{}`)
	heard := make(chan time.Duration, 1)
	go func() {
		began := time.Now()
		if got := r.phone(0, "wait", fmt.Sprintf(`{"since":%d}`, at.seq())); !strings.Contains(got.text, `"n":2`) {
			t.Errorf("got %s", got.text)
		}
		heard <- time.Since(began)
	}()
	time.Sleep(100 * time.Millisecond)
	r.host("state", `{"shared":{"n":2}}`)
	if took := <-heard; took > time.Second {
		t.Errorf("it took %v", took)
	}
}

// serve answers guests as band3 does, until the party's over.
func (r *rig) serve(answer func(device string, body map[string]any) string) {
	done := make(chan struct{})
	r.t.Cleanup(func() { r.host("close", `{}`); <-done })
	go func() {
		defer close(done)
		answers := []string{}
		for {
			got := r.host("next", `{"answers":[`+strings.Join(answers, ",")+`]}`)
			if got.status != 200 {
				return
			}
			answers = nil
			for _, c := range got.body["calls"].([]any) {
				one := c.(map[string]any)
				var body map[string]any
				_ = json.Unmarshal([]byte(one["body"].(string)), &body)
				answers = append(answers, fmt.Sprintf(`{"id":%v,"reply":%s}`, one["id"], answer(one["device"].(string), body)))
			}
		}
	}()
}

func TestGuestsAskAndBand3Answers(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	var mu sync.Mutex
	var seen []map[string]any
	r.serve(func(dev string, body map[string]any) string {
		mu.Lock()
		seen = append(seen, body)
		mu.Unlock()
		if body["do"] == "join" {
			r.host("state", `{"shared":{"q":1},"guests":{"new-token":{"me":{"name":"Bo"}}}}`)
			return `{"ok":true,"token":"new-token"}`
		}
		return `{"ok":false,"error":"Not that one"}`
	})
	// the answer has the page as they'd now see it, with the token they were just given
	got := r.phone(3, "call", `{"do":"join","name":"Bo","host":"stolen","pin":"1234"}`)
	if got.body["ok"] != true || got.body["token"] != "new-token" || !strings.Contains(got.text, `"name":"Bo"`) {
		t.Errorf("joining: %s", got.text)
	}
	if got := r.phone(3, "call", `{"do":"add","me":"new-token","song":"x"}`); got.body["ok"] != false || got.body["error"] != "Not that one" {
		t.Errorf("adding: %s", got.text)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0]["host"] != nil || seen[0]["pin"] != nil || seen[0]["name"] != "Bo" {
		t.Errorf("band3 was asked %v", seen)
	}
}

func TestOnlyWhatAGuestMayDoGetsThrough(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	for _, what := range []string{"login", "host_start", "host_press", "host_set", "state", "", "JOIN", "sign_out_others"} {
		if got := r.phone(0, "call", `{"do":"`+what+`","pin":"1234","host":"x"}`); got.status != 403 {
			t.Errorf("%q: %d %s", what, got.status, got.text)
		}
	}
	if got := r.phone(0, "call", `{"do":["join"]}`); got.status != 403 {
		t.Errorf("a list: %d", got.status)
	}
	if got := r.host("next", `{}`); len(got.body["calls"].([]any)) != 0 {
		t.Errorf("band3 got %s", got.text)
	}
}

func TestBand3HasToProveItself(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	other := "ffffffffffffffffffffffffffffffff"
	for _, what := range []string{"state", "songs", "next", "wake", "close"} {
		for _, auth := range []string{"", "Bearer ", "Bearer " + other, secret} {
			got := r.send("POST", "/p/api/host/"+what, `{}`, "Authorization", auth, "X-Party", code, "X-Songs", "s")
			if got.status != 404 {
				t.Errorf("%s with %q: %d", what, auth, got.status)
			}
		}
	}
	if got := r.send("POST", "/p/api/host/open", `{"code":"`+code+`"}`, "Authorization", "Bearer "+other); got.status != 409 {
		t.Errorf("taking someone's code: %d", got.status)
	}
	if got := r.send("POST", "/p/api/host/open", `{"code":"HJKLMNPQ","replaces":"`+code+`"}`, "Authorization", "Bearer "+other); got.status != 200 {
		t.Errorf("another party: %d", got.status)
	}
	if got := r.phone(0, "wait", `{}`); got.status != 200 {
		t.Errorf("the first party went with it: %d", got.status)
	}
	for _, bad := range []string{"", "short", "ABCDEFG0", "ABCDEFGHJ", "abcdefgh", "../../et"} {
		if got := r.send("POST", "/p/api/host/open", `{"code":"`+bad+`"}`, "Authorization", "Bearer "+secret); got.status != 400 {
			t.Errorf("the code %q: %d", bad, got.status)
		}
	}
}

func TestAccessKeys(t *testing.T) {
	r := newRig(t, quick(), "letmein", " second ")
	try := func(key string) int {
		return r.send("POST", "/p/api/host/open", `{"code":"`+code+`","key":"`+key+`"}`, "Authorization", "Bearer "+secret).status
	}
	if a, b := try(""), try("wrong"); a != 403 || b != 403 {
		t.Errorf("without the key: %d %d", a, b)
	}
	if a, b := try("letmein"), try("second"); a != 200 || b != 200 {
		t.Errorf("with it: %d %d", a, b)
	}
}

func TestBand3CanEndItsWait(t *testing.T) {
	l := quick()
	l.Hold = 5 * time.Second
	r := newRig(t, l)
	r.open()
	for _, first := range []bool{true, false} { // woken before it waits, and while it does
		began := time.Now()
		if first {
			r.host("wake", `{}`)
		} else {
			time.AfterFunc(50*time.Millisecond, func() { r.host("wake", `{}`) })
		}
		got := r.host("next", `{}`)
		if got.status != 200 || len(got.body["calls"].([]any)) != 0 || time.Since(began) > 2*time.Second {
			t.Errorf("woken first %v: %d after %v: %s", first, got.status, time.Since(began), got.text)
		}
	}
}

func TestANewCodeTakesGuestsAlong(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	r.host("state", `{"shared":{"q":1},"guests":{"tok":{"me":1}}}`)
	at := r.phone(1, "wait", `{"me":"tok"}`)
	stranger := r.phone(2, "wait", `{}`)
	waiting := make(chan reply, 1)
	go func() { waiting <- r.phone(2, "wait", fmt.Sprintf(`{"since":%d}`, stranger.seq())) }()
	time.Sleep(30 * time.Millisecond)
	got := r.send("POST", "/p/api/host/open", `{"code":"HJKLMNPQ","replaces":"`+code+`"}`, "Authorization", "Bearer "+secret)
	if got.status != 200 || got.body["state"] != true {
		t.Fatalf("the new code: %s", got.text)
	}
	if w := <-waiting; w.status != 404 {
		t.Errorf("someone with the old code, waiting: %d %s", w.status, w.text)
	}
	if got := r.phone(1, "wait", fmt.Sprintf(`{"me":"tok","since":%d}`, at.seq())); got.body["code"] != "HJKLMNPQ" {
		t.Errorf("a guest isn't told: %s", got.text)
	}
	for _, body := range []string{`{}`, `{"me":"guess"}`} {
		if got := r.phone(2, "wait", body); got.status != 404 || strings.Contains(got.text, "HJKLMNPQ") {
			t.Errorf("someone else with the old code: %d %s", got.status, got.text)
		}
		if got := r.phone(2, "call", `{"do":"join","name":"X"}`); got.status != 404 {
			t.Errorf("joining with the old code: %d", got.status)
		}
	}
}

func TestBand3Leaving(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	r.host("state", `{"shared":{"q":1}}`)
	at := r.phone(0, "wait", `{}`)
	time.Sleep(350 * time.Millisecond)
	got := r.phone(0, "wait", fmt.Sprintf(`{"since":%d}`, at.seq()))
	if got.body["away"] != true {
		t.Errorf("the page isn't told: %s", got.text)
	}
	if got := r.phone(0, "call", `{"do":"join"}`); got.body["ok"] != false || !strings.Contains(got.text, "isn't running") {
		t.Errorf("asking meanwhile: %s", got.text)
	}
	// back in time, with the same party
	r.open()
	if got := r.phone(0, "wait", fmt.Sprintf(`{"since":%d}`, got.seq())); got.body["away"] != false || got.body["shared"] == nil {
		t.Errorf("when it's back: %s", got.text)
	}
	time.Sleep(time.Second)
	if got := r.phone(0, "wait", `{}`); got.status != 404 {
		t.Errorf("long gone: %d", got.status)
	}
}

func TestBand3NotAnswering(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	began := time.Now()
	got := r.phone(0, "call", `{"do":"join","name":"X"}`)
	if got.body["ok"] != false || time.Since(began) > time.Second {
		t.Errorf("after %v: %s", time.Since(began), got.text)
	}
	// it isn't asked afterwards, when nobody's waiting to hear
	if got := r.host("next", `{}`); len(got.body["calls"].([]any)) != 0 {
		t.Errorf("asked late: %s", got.text)
	}
}

func TestAWholePartyAtOneAddress(t *testing.T) {
	l := quick()
	l.Hold = 400 * time.Millisecond
	r := newRig(t, l)
	r.open()
	r.host("state", `{"shared":{"q":1}}`)
	var wg sync.WaitGroup
	for n := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 4 {
				if got := r.phone(n, "wait", `{}`, "X-Forwarded-For", "203.0.113.5"); got.status != 200 {
					t.Errorf("phone %d: %d %s", n, got.status, got.text)
				}
			}
		}()
	}
	wg.Wait()
}

func TestLimits(t *testing.T) {
	l := quick()
	l.Parties, l.Phones, l.PhoneCalls, l.PhoneWaits, l.WrongCodes, l.AddressCalls = 1, 2, 3, 5, 3, 1000
	l.SongBytes, l.StateBytes, l.Guests = 2000, 1000, 2
	r := newRig(t, l)
	r.open()
	if got := r.send("POST", "/p/api/host/open", `{"code":"HJKLMNPQ"}`, "Authorization", "Bearer ffffffffffffffffffffffffffffffff"); got.status != 503 {
		t.Errorf("a second party: %d", got.status)
	}
	r.host("state", `{"shared":{"q":1}}`)
	if got := r.host("state", `{"shared":"`+strings.Repeat("x", 1000)+`"}`); got.status != 413 {
		t.Errorf("a big state: %d", got.status)
	}
	if got := r.host("state", `{"guests":{"a":1,"b":1,"c":1}}`); got.status != 413 {
		t.Errorf("many guests: %d", got.status)
	}
	if got := r.host("songs", `"`+strings.Repeat("x", 2000)+`"`); got.status != 413 {
		t.Errorf("a big song list: %d", got.status)
	}
	if got := r.phone(0, "call", `{"do":"add","song":"`+strings.Repeat("x", 5000)+`"}`); got.status != 413 {
		t.Errorf("a big call: %d", got.status)
	}

	// two phones wait, a third can't, and can when one has gone
	at := r.phone(0, "wait", `{}`).seq()
	var wg sync.WaitGroup
	for n := range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); r.phone(n, "wait", fmt.Sprintf(`{"since":%d}`, at)) }()
	}
	time.Sleep(50 * time.Millisecond)
	if got := r.phone(2, "wait", `{}`); got.status != 503 {
		t.Errorf("a third phone: %d", got.status)
	}
	wg.Wait()
	// they're only between two requests, for now
	if got := r.phone(2, "wait", `{}`); got.status != 503 {
		t.Errorf("a third phone, at once: %d", got.status)
	}
	if got := r.host("state", `{"shared":{"n":2}}`); got.body["phones"] != 2.0 {
		t.Errorf("band3 is told of phones: %s", got.text)
	}
	time.Sleep(100 * time.Millisecond)
	if got := r.phone(2, "wait", `{}`); got.status != 200 {
		t.Errorf("a third phone, later: %d", got.status)
	}

	r.serve(func(string, map[string]any) string { return `{"ok":true}` })
	last := 0
	for range 4 {
		last = r.phone(7, "call", `{"do":"join"}`).status
	}
	if last != 429 {
		t.Errorf("a fourth call in a minute: %d", last)
	}
	if got := r.phone(8, "call", `{"do":"join"}`); got.status != 200 {
		t.Errorf("another phone's first: %d", got.status)
	}
	for range 6 {
		last = r.phone(9, "wait", `{}`).status
	}
	if last != 429 {
		t.Errorf("a phone asking again and again: %d", last)
	}

	// guessing codes, from its own address
	guess := func() int {
		return r.send("POST", "/p/api/ZZZZZZZZ/wait", `{}`, "Cookie", deviceCookie+"="+device(1), "X-Forwarded-For", "203.0.113.9").status
	}
	for range 3 {
		if got := guess(); got != 404 {
			t.Errorf("a wrong code: %d", got)
		}
	}
	if got := guess(); got != 429 {
		t.Errorf("one too many: %d", got)
	}
	if got := r.phone(1, "wait", `{}`, "X-Forwarded-For", "203.0.113.9"); got.status != 429 {
		t.Errorf("the right code after them: %d", got.status)
	}
	time.Sleep(100 * time.Millisecond) // the phones there are gone
	if got := r.phone(1, "wait", `{}`, "X-Forwarded-For", "203.0.113.10"); got.status != 200 {
		t.Errorf("someone elsewhere: %d", got.status)
	}
	// an address a visitor made up is before the one Caddy adds
	if got := r.phone(1, "wait", `{}`, "X-Forwarded-For", "198.51.100.1, 203.0.113.9"); got.status != 429 {
		t.Errorf("a made-up address: %d", got.status)
	}
}

func TestAnEndedPartysCodeIsntAGuess(t *testing.T) {
	l := quick()
	l.WrongCodes = 2
	r := newRig(t, l)
	r.open()
	r.host("close", `{}`)
	for range 5 {
		if got := r.phone(0, "wait", `{}`); got.status != 404 {
			t.Errorf("got %d", got.status)
		}
	}
}

func TestNotFromAnotherSitesPage(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	for _, what := range []string{"wait", "call"} {
		if got := r.phone(0, what, `{"do":"join"}`, "Content-Type", "text/plain"); got.status != 415 {
			t.Errorf("%s as text: %d", what, got.status)
		}
		if got := r.send("POST", "/p/api/"+code+"/"+what, `{"do":"join"}`); got.status != 403 {
			t.Errorf("%s without the cookie: %d", what, got.status)
		}
	}
}

func TestSongs(t *testing.T) {
	r := newRig(t, quick())
	r.open()
	list := `{"songs":["` + strings.Repeat("la ", 500) + `"]}`
	r.host("songs", list)
	get := func(v, accept string) (*http.Response, []byte) {
		req, _ := http.NewRequest("GET", r.web.URL+"/p/api/"+code+"/songs?v="+v, nil)
		req.Header.Set("Accept-Encoding", accept)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp, data
	}
	if resp, data := get("s1", "gzip"); resp.Header.Get("Content-Encoding") != "gzip" || string(expand(data)) != list || len(data) > 200 {
		t.Errorf("gzipped: %d bytes, %v", len(data), resp.Header)
	}
	if _, data := get("s1", "identity"); string(data) != list {
		t.Errorf("plain: %d bytes", len(data))
	}
	if resp, _ := get("s0", "gzip"); resp.StatusCode != 404 {
		t.Errorf("an old list: %d", resp.StatusCode)
	}
	if got := r.host("open", `{"code":"`+code+`"}`); got.body["songs"] != "s1" {
		t.Errorf("band3 isn't told it's here: %s", got.text)
	}
}

func TestThePage(t *testing.T) {
	r := newRig(t, quick())
	resp, err := http.Get(r.web.URL + "/p/" + code)
	if err != nil {
		t.Fatal(err)
	}
	html, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	policy := resp.Header.Get("Content-Security-Policy")
	if strings.Contains(policy, "unsafe") || strings.Count(policy, "'sha256-") != bytes.Count(html, []byte("<script>")) {
		t.Errorf("the policy: %s", policy)
	}
	if bytes.Contains(html, []byte("/party/")) || bytes.Contains(html, []byte("onclick=")) || bytes.Contains(html, []byte("style=")) {
		t.Error("the page has something the server or its policy doesn't")
	}
	c := resp.Cookies()
	if len(c) != 1 || !c[0].HttpOnly || c[0].Path != "/p/" || len(c[0].Value) != 32 {
		t.Errorf("cookies: %v", c)
	}
	if n := bytes.Count(html, []byte("/p/assets/")); n != 2 {
		t.Errorf("%d assets", n)
	}
	for name := range r.s.pages.assets {
		got := r.send("GET", "/p/assets/"+name, "")
		if got.status != 200 || len(got.text) < 1000 {
			t.Errorf("%s: %d, %d bytes", name, got.status, len(got.text))
		}
	}
	for _, path := range []string{"/p/assets/party.html", "/p/assets/..%2Fservice.go", "/p/" + code + "/x", "/"} {
		if got := r.send("GET", path, ""); got.status != 404 {
			t.Errorf("%s: %d", path, got.status)
		}
	}
}

func TestTheMonthsTraffic(t *testing.T) {
	l := quick()
	l.MonthBytes = 2000
	r := newRig(t, l)
	r.open()
	r.host("state", `{"shared":"`+strings.Repeat("x", 500)+`"}`)
	for range 5 {
		r.phone(0, "wait", `{}`)
	}
	if got := r.send("POST", "/p/api/host/open", `{"code":"HJKLMNPQ"}`, "Authorization", "Bearer ffffffffffffffffffffffffffffffff"); got.status != 503 {
		t.Errorf("a new party: %d", got.status)
	}
	// the one under way goes on, also when band3 has to open it again
	r.open()
	if got := r.phone(0, "wait", `{}`); got.status != 200 {
		t.Errorf("the party under way: %d", got.status)
	}

	path := filepath.Join(t.TempDir(), "traffic.json")
	m := openMonth(path)
	m.add(1000)
	m.save()
	if _, sent := openMonth(path).look(); sent != 1000+around {
		t.Errorf("kept %d", sent)
	}
	_ = os.WriteFile(path, []byte(`{"month":"2001-01","sent":999999}`), 0o600)
	if _, sent := openMonth(path).look(); sent != 0 {
		t.Errorf("another month's: %d", sent)
	}
}
