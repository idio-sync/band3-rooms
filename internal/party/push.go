package party

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Notifications for a phone that's locked or doing something else: web push,
// which goes by way of the browser's maker. What it says is encrypted for the
// phone (RFC 8291), and signed with the server's own key (RFC 8292), which the
// phone ties its subscription to. So the key has to outlive a restart.

// subscription is where a phone's notifications go, as its browser gives it.
type subscription struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// pushServer is whether an address is one of the browser makers' push servers.
// Phones say where to send, so without this they could have the server call
// anything.
func pushServer(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "fcm.googleapis.com" || // Chrome, Samsung Internet, Opera, Brave
		host == "updates.push.services.mozilla.com" ||
		strings.HasSuffix(host, ".push.apple.com") ||
		strings.HasSuffix(host, ".notify.windows.com") // Edge
}

var b64 = base64.RawURLEncoding

type pusher struct {
	key     *ecdsa.PrivateKey
	public  string // for the page to subscribe with
	contact string // whom a push server's owner could ask about the server
	web     *http.Client
	allowed func(*url.URL) bool
	waits   []time.Duration // before each further try, for the ones nobody is waiting on
	slots   chan struct{}   // as many at once

	mu     sync.Mutex
	tokens map[string]signed // by the push server they're for
}

type signed struct {
	token string
	until time.Time
}

// newPusher takes the key that's in keyFile, or makes one and puts it there. With
// "" it's for this run only, and phones subscribe again after the next.
func newPusher(keyFile, contact string) (*pusher, error) {
	var d []byte
	if keyFile != "" {
		text, err := os.ReadFile(keyFile)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("the notifications' key: %w", err)
		}
		if err == nil {
			if d, err = b64.DecodeString(strings.TrimSpace(string(text))); err != nil {
				return nil, fmt.Errorf("%s isn't a notifications' key", keyFile)
			}
		}
	}
	made := d == nil
	if made {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		d = k.Bytes()
	}
	k, err := ecdh.P256().NewPrivateKey(d)
	if err != nil {
		return nil, fmt.Errorf("%s isn't a notifications' key", keyFile)
	}
	if made && keyFile != "" {
		if err := os.WriteFile(keyFile, []byte(b64.EncodeToString(d)+"\n"), 0o600); err != nil {
			return nil, fmt.Errorf("the notifications' key: %w", err)
		}
	}
	point := k.PublicKey().Bytes()
	return &pusher{
		key: &ecdsa.PrivateKey{
			PublicKey: ecdsa.PublicKey{
				Curve: elliptic.P256(), X: new(big.Int).SetBytes(point[1:33]), Y: new(big.Int).SetBytes(point[33:]),
			},
			D: new(big.Int).SetBytes(d),
		},
		public: b64.EncodeToString(point), contact: contact, allowed: pushServer,
		waits: []time.Duration{3 * time.Second, 12 * time.Second}, slots: make(chan struct{}, 8),
		tokens: map[string]signed{},
		web: &http.Client{
			Timeout: 10 * time.Second,
			// to somewhere that isn't a push server, maybe
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// good is whether sub is one that can be sent to.
func (p *pusher) good(sub subscription) bool {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || len(sub.Endpoint) > 1000 || !p.allowed(u) {
		return false
	}
	_, _, err = sub.secrets()
	return err == nil
}

func (sub subscription) secrets() (*ecdh.PublicKey, []byte, error) {
	point, err := b64.DecodeString(strings.TrimRight(sub.Keys.P256dh, "="))
	if err != nil {
		return nil, nil, err
	}
	auth, err := b64.DecodeString(strings.TrimRight(sub.Keys.Auth, "="))
	if err != nil {
		return nil, nil, err
	}
	if len(auth) != 16 {
		return nil, nil, errors.New("the secret isn't 16 bytes")
	}
	phone, err := ecdh.P256().NewPublicKey(point)
	return phone, auth, err
}

// seal encrypts text for one phone, with a key pair and a salt for this once
// (RFC 8291, and RFC 8188's aes128gcm with the one record).
func seal(text []byte, sub subscription, once *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	phone, auth, err := sub.secrets()
	if err != nil {
		return nil, err
	}
	shared, err := once.ECDH(phone)
	if err != nil {
		return nil, err
	}
	mine := once.PublicKey().Bytes()
	// with parameters of these sizes HKDF has nothing to fail at
	both, _ := hkdf.Key(sha256.New, shared, auth, "WebPush: info\x00"+string(phone.Bytes())+string(mine), 32)
	key, _ := hkdf.Key(sha256.New, both, salt, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Key(sha256.New, both, salt, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := append([]byte{}, salt...)
	out = binary.BigEndian.AppendUint32(out, 4096)
	out = append(out, byte(len(mine)))
	out = append(out, mine...)
	// 2: the last record
	return gcm.Seal(out, nonce, append(append([]byte{}, text...), 2), nil), nil
}

// sign is the Authorization header for a push server. The same one for some
// hours: Apple wants no new one within the hour.
func (p *pusher) sign(server string, now time.Time) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tokens[server]; ok && now.Before(t.until) {
		return t.token, nil
	}
	claims, _ := json.Marshal(map[string]any{"aud": server, "exp": now.Add(12 * time.Hour).Unix(), "sub": p.contact})
	text := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	token := "vapid t=" + text + "." + b64.EncodeToString(sig) + ", k=" + p.public
	if len(p.tokens) > 100 {
		p.tokens = map[string]signed{}
	}
	p.tokens[server] = signed{token, now.Add(6 * time.Hour)}
	return token, nil
}

// sent is how a notification fared.
type sent int

const (
	arrived sent = iota // at the push server, that is
	refused             // and it will be the next time too
	missed              // the push server can't be reached, or is busy
)

// send takes a notification to the push server, which has ttl to get it to the
// phone. When the server can't take it just now it tries again after each of
// waits, unless stop.
// It returns the last answer's status as well, 0 for none.
func (p *pusher) send(sub subscription, text []byte, ttl time.Duration, waits []time.Duration, stop <-chan struct{}, count func(int)) (sent, int) {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || !p.allowed(u) {
		return refused, 0
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-stop:
		return missed, 0
	}
	began, status := time.Now(), 0
	for try := 0; ; try++ {
		left := ttl - time.Since(began)
		if left < time.Second {
			return missed, status
		}
		if status, err = p.post(u, sub, text, left, count); err != nil {
			return refused, status
		}
		switch {
		case status >= 200 && status < 300:
			return arrived, status
		case status != 0 && status != http.StatusTooManyRequests && status < 500:
			return refused, status
		}
		if try >= len(waits) {
			return missed, status
		}
		select {
		case <-time.After(waits[try]):
		case <-stop:
			return missed, status
		}
	}
}

// post is one try. An error is one there's no use trying again after; a push
// server that can't be reached is status 0.
func (p *pusher) post(u *url.URL, sub subscription, text []byte, ttl time.Duration, count func(int)) (int, error) {
	once, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	body, err := seal(text, sub, once, salt)
	if err != nil {
		return 0, err
	}
	who, err := p.sign(u.Scheme+"://"+u.Host, time.Now())
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", who)
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", fmt.Sprint(int(ttl.Seconds())))
	req.Header.Set("Urgency", "high") // a phone asleep is to wake for it
	req.Header.Set("User-Agent", "band3-party")
	count(len(body) + len(who) + len(sub.Endpoint))
	resp, err := p.web.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}
