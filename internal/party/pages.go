package party

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The guests' page is band3's own (web/party.html, party.js and party.css in its
// repository), copied here by scripts/copy-party-page.py. It's never one that
// band3 sends: then anyone could put a page of theirs on this address.
//
//go:embed web/party.html web/party.js web/party.css
var web embed.FS

// What only a page with https can use, so band3's own has none of it.
//
//go:embed own
var own embed.FS

type file struct {
	kind        string
	plain, gzip []byte
}

type pages struct {
	html   file
	policy string // the page's Content-Security-Policy
	assets map[string]file
	own    map[string]file // by their names, which the page and the phone know
}

var inline = regexp.MustCompile(`(?s)<script>(.*?)</script>`)

// pushKey is what the page subscribes to notifications with.
func loadPages(pushKey string) (*pages, error) {
	p := &pages{assets: map[string]file{}, own: map[string]file{}}
	for name, kind := range map[string]string{
		"worker.js": "text/javascript; charset=utf-8", "icon.png": "image/png", "badge.png": "image/png",
	} {
		data, err := own.ReadFile("own/" + name)
		if err != nil {
			return nil, err
		}
		p.own[name] = file{kind, data, compress(data)}
	}
	html, err := web.ReadFile("web/party.html")
	if err != nil {
		return nil, err
	}
	text := string(bytes.ReplaceAll(html, []byte("\r\n"), []byte("\n")))
	for _, a := range []struct{ name, from, ext, kind string }{
		{"web/party.js", "/party/shared.js", ".js", "text/javascript; charset=utf-8"},
		{"web/party.css", "/party/style.css", ".css", "text/css; charset=utf-8"},
	} {
		data, err := web.ReadFile(a.name)
		if err != nil {
			return nil, err
		}
		// named for what's in it, so a phone keeps it until it changes
		sum := sha256.Sum256(data)
		name := hex.EncodeToString(sum[:8]) + a.ext
		if n := strings.Count(text, `"`+a.from+`"`); n != 1 {
			return nil, fmt.Errorf("party.html has %q %d times, not once", a.from, n)
		}
		text = strings.Replace(text, `"`+a.from+`"`, `"/p/assets/`+name+`"`, 1)
		p.assets[name] = file{a.kind, data, compress(data)}
	}
	if strings.Count(text, "<title>") != 1 {
		return nil, fmt.Errorf("party.html has no title, or several")
	}
	text = strings.Replace(text, "<title>", `<meta name="push-key" content="`+pushKey+`">`+"\n<title>", 1)
	// only the page's own scripts run, by what's in them
	scripts := "'self'"
	for _, m := range inline.FindAllStringSubmatch(text, -1) {
		sum := sha256.Sum256([]byte(m[1]))
		scripts += " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	p.policy = "default-src 'none'; script-src " + scripts + "; style-src 'self'; connect-src 'self'; worker-src 'self'; " +
		"img-src 'self' data:; font-src data:; media-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	p.html = file{"text/html; charset=utf-8", []byte(text), compress([]byte(text))}
	return p, nil
}

func (f file) serve(w http.ResponseWriter, r *http.Request, m *month) {
	h := w.Header()
	h.Set("Content-Type", f.kind)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	body := f.plain
	if takesGzip(r) {
		h.Set("Content-Encoding", "gzip")
		body = f.gzip
	}
	n, _ := w.Write(body)
	m.add(n)
}

func (p *pages) asset(m *month) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f, ok := p.assets[r.PathValue("name")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		f.serve(w, r, m)
	}
}

func (p *pages) ours(name string, m *month) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		keep := "public, max-age=604800"
		if strings.HasSuffix(name, ".js") {
			keep = "no-cache"
		}
		w.Header().Set("Cache-Control", keep)
		p.own[name].serve(w, r, m)
	}
}

// page is the same whatever the code: it finds out whether there's such a party
// by asking, which counts wrong guesses.
func (s *Service) page(w http.ResponseWriter, r *http.Request) {
	if deviceOf(r) == "" {
		// tells one phone from another, as a whole party can share an address
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		http.SetCookie(w, &http.Cookie{
			Name: deviceCookie, Value: hex.EncodeToString(b), Path: "/p/", MaxAge: 365 * 24 * 3600,
			HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: r.Header.Get("X-Forwarded-Proto") == "https",
		})
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", s.pages.policy)
	s.pages.html.serve(w, r, s.month)
}

const deviceCookie = "band3_party_device"

func deviceOf(r *http.Request) string {
	c, err := r.Cookie(deviceCookie)
	if err != nil || len(c.Value) != 32 {
		return ""
	}
	if _, err := hex.DecodeString(c.Value); err != nil {
		return ""
	}
	return c.Value
}

// ---- gzip, done here rather than by Caddy so that what's sent can be counted

func takesGzip(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
}

func compress(data []byte) []byte {
	var out bytes.Buffer
	z, _ := gzip.NewWriterLevel(&out, gzip.DefaultCompression)
	_, _ = z.Write(data)
	_ = z.Close()
	return out.Bytes()
}

func expand(data []byte) []byte {
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	out, _ := io.ReadAll(z)
	return out
}

// ---- the month's traffic

// month counts what's been sent, about: each answer's bytes and what goes around them.
type month struct {
	mu    sync.Mutex
	path  string
	dirty bool
	State struct {
		Month string `json:"month"`
		Sent  int64  `json:"sent"`
	}
}

const around = 300 // an answer's headers and the packets' own

func openMonth(path string) *month {
	m := &month{path: path}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &m.State)
		}
	}
	return m
}

// turn starts a new month's count. The lock is held.
func (m *month) turn() {
	if now := time.Now().UTC().Format("2006-01"); m.State.Month != now {
		m.State.Month, m.State.Sent, m.dirty = now, 0, true
	}
}

func (m *month) add(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn()
	m.State.Sent += int64(n + around)
	m.dirty = true
}

func (m *month) over(limit int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn()
	return m.State.Sent >= limit
}

func (m *month) look() (string, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn()
	return m.State.Month, m.State.Sent
}

func (m *month) save() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.path == "" || !m.dirty {
		return
	}
	data, _ := json.Marshal(m.State)
	if os.WriteFile(m.path+".partial", data, 0o600) == nil && os.Rename(m.path+".partial", m.path) == nil {
		m.dirty = false
	}
}
