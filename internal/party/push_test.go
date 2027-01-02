package party

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func raw(t *testing.T, text string) []byte {
	t.Helper()
	b, err := b64.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// RFC 8291's own example (section 5)
func TestSealAsTheStandardDoes(t *testing.T) {
	var sub subscription
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	once, err := ecdh.P256().NewPrivateKey(raw(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := seal([]byte("When I grow up, I want to be a watermelon"), sub, once, raw(t, "DGv6ra1nlYgDCS1FRnbzlw"))
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if err != nil || b64.EncodeToString(got) != want {
		t.Errorf("sealed as %s (%v)", b64.EncodeToString(got), err)
	}
}

func TestOnlyPushServersAreSentTo(t *testing.T) {
	for address, want := range map[string]bool{
		"https://fcm.googleapis.com/fcm/send/abc":              true,
		"https://updates.push.services.mozilla.com/wpush/v2/a": true,
		"https://web.push.apple.com/QGuQ":                      true,
		"https://wns2-by3p.notify.windows.com/w/?token=abc":    true,
		"http://fcm.googleapis.com/fcm/send/abc":               false,
		"https://fcm.googleapis.com:8443/fcm/send/abc":         false,
		"https://me@fcm.googleapis.com/":                       false,
		"https://fcm.googleapis.com.example.com/":              false,
		"https://example.com/fcm.googleapis.com":               false,
		"https://push.apple.com.example.com/":                  false,
		"https://evilpush.apple.com/":                          false,
		"https://127.0.0.1/":                                   false,
		"https://[::1]/":                                       false,
		"https://metadata.google.internal/":                    false,
		"file:///etc/passwd":                                   false,
		"":                                                     false,
	} {
		u, err := url.Parse(address)
		if err != nil || pushServer(u) != want {
			t.Errorf("%s: %v (%v)", address, !want, err)
		}
	}
}

func TestTheKeyIsKept(t *testing.T) {
	file := filepath.Join(t.TempDir(), "push-key")
	one, err := newPusher(file, "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	two, err := newPusher(file, "https://example.com")
	if err != nil || one.public != two.public {
		t.Errorf("another key after a restart (%v)", err)
	}
	other, _ := newPusher("", "https://example.com")
	if other.public == one.public {
		t.Error("the same key without the file")
	}
	// never over something that isn't one
	_ = os.WriteFile(file, []byte("something else"), 0o600)
	if _, err := newPusher(file, ""); err == nil {
		t.Error("took a file that isn't a key")
	}
	if text, _ := os.ReadFile(file); string(text) != "something else" {
		t.Error("wrote over it")
	}
}

func TestTheSignature(t *testing.T) {
	p, _ := newPusher("", "https://example.com/who")
	now := time.Now()
	header, err := p.sign("https://web.push.apple.com", now)
	if err != nil {
		t.Fatal(err)
	}
	token, key, _ := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	if len(parts) != 3 || key != p.public {
		t.Fatalf("header: %s", header)
	}
	sig, sum := raw(t, parts[2]), sha256.Sum256([]byte(parts[0]+"."+parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&p.key.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the signature doesn't hold")
	}
	var claims struct {
		Aud, Sub string
		Exp      int64
	}
	_ = json.Unmarshal(raw(t, parts[1]), &claims)
	if claims.Aud != "https://web.push.apple.com" || claims.Sub != "https://example.com/who" ||
		claims.Exp <= now.Unix() || claims.Exp > now.Add(24*time.Hour).Unix() {
		t.Errorf("claims: %+v", claims)
	}
	// Apple: not a new one within the hour, and one that's run out is no good
	if again, _ := p.sign("https://web.push.apple.com", now.Add(5*time.Hour)); again != header {
		t.Error("signed again after 5 hours")
	}
	if later, _ := p.sign("https://web.push.apple.com", now.Add(7*time.Hour)); later == header {
		t.Error("the same one after 7 hours")
	}
	if other, _ := p.sign("https://fcm.googleapis.com", now); other == header {
		t.Error("the same one for another server")
	}
}

// ---- a push server and phones of our own

type fakePush struct {
	web  *httptest.Server
	mu   sync.Mutex
	got  []notice // as the phones read them
	head []http.Header
	next []int // statuses, then 201
	keys map[string]*ecdh.PrivateKey
}

var phoneSecret = []byte("sixteen bytes ok")

func newFakePush(t *testing.T, r *rig) *fakePush {
	t.Helper()
	f := &fakePush{keys: map[string]*ecdh.PrivateKey{}}
	f.web = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		status := http.StatusCreated
		if len(f.next) > 0 {
			status, f.next = f.next[0], f.next[1:]
		}
		if status == http.StatusCreated {
			var n notice
			if err := json.Unmarshal(unseal(body, f.keys[req.URL.Path]), &n); err != nil {
				t.Errorf("a phone can't read it: %v", err)
			}
			f.got = append(f.got, n)
			f.head = append(f.head, req.Header.Clone())
		}
		if status == http.StatusFound {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(f.web.Close)
	r.s.push.allowed = func(u *url.URL) bool { return "http://"+u.Host == f.web.URL }
	r.s.push.waits = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	return f
}

// phone is what phone n's browser says to send to.
func (f *fakePush) phone(n int) string {
	path := fmt.Sprintf("/phone/%d", n)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.keys[path] == nil {
		f.keys[path], _ = ecdh.P256().GenerateKey(rand.Reader)
	}
	return fmt.Sprintf(`{"endpoint":%q,"expirationTime":null,"keys":{"p256dh":%q,"auth":%q}}`, f.web.URL+path,
		b64.EncodeToString(f.keys[path].PublicKey().Bytes()), b64.EncodeToString(phoneSecret))
}

// unseal is seal, from the phone's side.
func unseal(body []byte, mine *ecdh.PrivateKey) []byte {
	if mine == nil || len(body) < 86 {
		return nil
	}
	salt, theirs := body[:16], body[21:86]
	key, err := ecdh.P256().NewPublicKey(theirs)
	if err != nil {
		return nil
	}
	shared, _ := mine.ECDH(key)
	both, _ := hkdf.Key(sha256.New, shared, phoneSecret, "WebPush: info\x00"+string(mine.PublicKey().Bytes())+string(theirs), 32)
	k, _ := hkdf.Key(sha256.New, both, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, both, salt, "Content-Encoding: nonce\x00", 12)
	block, _ := aes.NewCipher(k)
	gcm, _ := cipher.NewGCM(block)
	text, err := gcm.Open(nil, nonce, body[86:], nil)
	if err != nil {
		return nil
	}
	return bytes.TrimSuffix(text, []byte{2})
}

// told waits for n notifications in all, and a moment for any too many.
func (f *fakePush) told(t *testing.T, n int) []notice {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		f.mu.Lock()
		enough := len(f.got) >= n
		f.mu.Unlock()
		if enough {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.got) != n {
		t.Errorf("%d notifications, not %d: %+v", len(f.got), n, f.got)
		return make([]notice, n)
	}
	return f.got
}

const guests = `"guests":{"ann":{"me":{"id":1,"name":"Ann"}},"bo":{"me":{"id":2,"name":"Bo"}},"cy":{"me":{"id":3,"name":"Cy"}}}`

func showing(up int) string {
	return fmt.Sprintf(`"shared":{"up":%d,"queue":[
		{"id":7,"title":"Sunday Driver","slots":[{"part":"drums","guest":1,"name":"Ann"},{"part":"harm2","guest":1,"name":"Ann"},{"part":"bass","guest":2,"name":"Bo"},{"part":"guitar"}]},
		{"id":8,"title":"Roam","slots":[{"part":"vocals","guest":3,"name":"Cy"}]}]}`, up)
}

func TestTellingWhoIsUp(t *testing.T) {
	r := newRig(t, quick())
	f := newFakePush(t, r)
	r.open()
	r.host("state", "{"+showing(0)+","+guests+"}")
	for n, who := range []string{"ann", "bo", "cy"} {
		if got := r.phone(n, "push", `{"me":"`+who+`","sub":`+f.phone(n)+`}`); got.body["ok"] != true {
			t.Fatalf("%s: %s", who, got.text)
		}
	}
	f.told(t, 0) // nobody is up, and nobody asked for a first one

	r.host("state", "{"+showing(7)+"}")
	got := f.told(t, 2)
	by := map[string]notice{got[0].Title: got[0], got[1].Title: got[1]}
	if ann := by["You're up: drums and harmony 2"]; ann.Body != "Sunday Driver, with Bo" || ann.URL != "/p/"+code || ann.Tag != "up-7" {
		t.Errorf("told %+v", got)
	}
	if bo := by["You're up: bass"]; !strings.HasPrefix(bo.Body, "Sunday Driver, with Ann") {
		t.Errorf("told %+v", got)
	}
	f.mu.Lock()
	h := f.head[0]
	f.mu.Unlock()
	if h.Get("Urgency") != "high" || h.Get("TTL") == "" || h.Get("TTL") == "0" || h.Get("Content-Encoding") != "aes128gcm" {
		t.Errorf("headers: %v", h)
	}

	// once for a song, whatever else changes, or the host goes back and forth
	r.host("state", "{"+showing(7)+","+guests+"}")
	r.host("state", "{"+showing(0)+"}")
	r.host("state", "{"+showing(7)+"}")
	f.told(t, 2)
	r.host("state", "{"+showing(8)+"}")
	if got := f.told(t, 3)[2]; got.Title != "You're up: vocals" || got.Body != "Roam" {
		t.Errorf("told %+v", got)
	}
	r.host("state", "{"+showing(7)+"}")
	r.host("state", "{"+showing(8)+"}")
	f.told(t, 3)
}

func TestTurningNotificationsOnAndOff(t *testing.T) {
	r := newRig(t, quick())
	f := newFakePush(t, r)
	r.open()
	r.host("state", "{"+showing(0)+","+guests+"}")

	if got := r.phone(0, "push", `{"me":"ann","hello":true,"sub":`+f.phone(0)+`}`); got.body["ok"] != true {
		t.Fatalf("on: %s", got.text)
	}
	if got := f.told(t, 1)[0]; got.Title != "Notifications work" {
		t.Errorf("first: %+v", got)
	}
	if got := r.phone(0, "wait", `{"me":"ann"}`); got.body["push"] != "on" {
		t.Errorf("Ann's page got %s", got.text)
	}
	if got := r.phone(1, "wait", `{"me":"bo"}`); got.body["push"] != nil {
		t.Errorf("Bo's page got %s", got.text)
	}

	// the same phone as someone else: only the one of them
	r.phone(0, "push", `{"me":"bo","sub":`+f.phone(0)+`}`)
	r.host("state", "{"+showing(7)+"}")
	if got := f.told(t, 2)[1]; got.Title != "You're up: bass" {
		t.Errorf("told %+v", got)
	}
	r.phone(0, "push", `{"me":"bo","sub":null}`)
	r.phone(1, "push", `{"me":"cy","sub":`+f.phone(1)+`}`)
	if got := r.phone(0, "wait", `{"me":"bo"}`); got.body["push"] != nil {
		t.Errorf("off, Bo's page got %s", got.text)
	}
	// a guest the host has let go gets no more, also once they're back
	r.host("state", `{"guests":{"ann":{"me":{"id":1}}}}`)
	r.host("state", "{"+showing(8)+","+guests+"}")
	f.told(t, 2)
}

func TestWhoMayTurnThemOn(t *testing.T) {
	r := newRig(t, quick())
	f := newFakePush(t, r)
	r.open()
	r.host("state", "{"+showing(0)+","+guests+"}")
	good := f.phone(0)
	for name, c := range map[string]struct {
		body   string
		status int
	}{
		"nobody we know":    {`{"me":"dee","sub":` + good + `}`, 403},
		"without a name":    {`{"sub":` + good + `}`, 403},
		"somewhere else":    {`{"me":"ann","sub":` + strings.Replace(good, f.web.URL, "https://example.com", 1) + `}`, 400},
		"no keys":           {`{"me":"ann","sub":{"endpoint":"` + f.web.URL + `/phone/0"}}`, 400},
		"a key that's none": {`{"me":"ann","sub":{"endpoint":"` + f.web.URL + `/phone/0","keys":{"p256dh":"BBBB","auth":"` + b64.EncodeToString(phoneSecret) + `"}}}`, 400},
		"far too long":      {`{"me":"ann","sub":` + strings.Replace(good, "/phone/0", "/"+strings.Repeat("x", 2000), 1) + `}`, 400},
	} {
		if got := r.phone(0, "push", c.body); got.status != c.status || got.body["ok"] != false {
			t.Errorf("%s: %d %s", name, got.status, got.text)
		}
	}
	if got := r.send("POST", "/p/api/"+code+"/push", `{"me":"ann","sub":`+good+`}`); got.status != 403 {
		t.Errorf("without cookies: %d", got.status)
	}
	r.host("state", "{"+showing(7)+"}")
	f.told(t, 0)
}

func TestNotificationsThatFail(t *testing.T) {
	r := newRig(t, quick())
	f := newFakePush(t, r)
	r.open()
	r.host("state", "{"+showing(0)+","+guests+"}")

	// turned down to begin with: the page hears why
	f.next = []int{403}
	if got := r.phone(0, "push", `{"me":"ann","hello":true,"sub":`+f.phone(0)+`}`); got.body["ok"] != false || got.body["error"] == nil {
		t.Errorf("turned down: %s", got.text)
	}
	// busy for a moment: it gets there
	r.phone(0, "push", `{"me":"ann","sub":`+f.phone(0)+`}`)
	f.mu.Lock()
	f.next = []int{503, 429}
	f.mu.Unlock()
	r.host("state", "{"+showing(7)+"}")
	f.told(t, 1)

	// gone: the page says so, and no more are sent there
	r.phone(2, "push", `{"me":"cy","sub":`+f.phone(2)+`}`)
	f.mu.Lock()
	f.next = []int{410}
	f.mu.Unlock()
	seq := r.phone(2, "wait", `{"me":"cy"}`).seq()
	r.host("state", "{"+showing(8)+"}")
	failed := false
	for try := 0; try < 10 && !failed; try++ {
		got := r.phone(2, "wait", fmt.Sprintf(`{"me":"cy","since":%d}`, seq))
		seq, failed = max(seq, got.seq()), got.body["push"] == "failed"
	}
	if !failed {
		t.Error("Cy's page doesn't know")
	}
	// it's never led elsewhere
	r.phone(1, "push", `{"me":"bo","sub":`+f.phone(1)+`}`)
	f.mu.Lock()
	f.next = []int{302}
	f.mu.Unlock()
	if got := r.phone(1, "push", `{"me":"bo","hello":true,"sub":`+f.phone(1)+`}`); got.body["ok"] != false {
		t.Errorf("led elsewhere: %s", got.text)
	}
	f.told(t, 1)
}

func TestWhatNotificationsNeedIsServed(t *testing.T) {
	r := newRig(t, quick())
	page := r.send("GET", "/p/"+code, "")
	if !strings.Contains(page.text, `<meta name="push-key" content="`+r.s.push.public+`">`) {
		t.Error("the page has no key")
	}
	for name, kind := range map[string]string{"worker.js": "text/javascript", "icon.png": "image/png", "badge.png": "image/png"} {
		resp, err := http.Get(r.web.URL + "/p/" + name)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), kind) || len(data) < 200 {
			t.Errorf("%s: %d %s, %d bytes", name, resp.StatusCode, resp.Header.Get("Content-Type"), len(data))
		}
	}
}
