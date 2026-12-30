package reports

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub is the parts of its API the reports need, signed in as a GitHub App
// installed on the reports repository.
type GitHub struct {
	api   string // https://api.github.com
	repo  string // owner/name
	appID string
	key   *rsa.PrivateKey
	http  *http.Client
	now   func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// NewGitHub takes the app's ID and its private key, a PEM file's contents.
func NewGitHub(api, repo, appID string, keyPEM []byte) (*GitHub, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("the app's key isn't a PEM file")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		k, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		rk, ok := k.(*rsa.PrivateKey)
		if err8 != nil || !ok {
			return nil, errors.New("the app's key isn't an RSA private key")
		}
		key = rk
	}
	if owner, name, ok := strings.Cut(repo, "/"); !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return nil, fmt.Errorf("%q isn't a repository's owner/name", repo)
	}
	u, err := url.Parse(api)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !loopbackHost(u.Hostname())) {
		return nil, fmt.Errorf("%q isn't an https address", api)
	}
	return &GitHub{
		api: strings.TrimRight(api, "/"), repo: repo, appID: appID, key: key, now: time.Now,
		// a redirect isn't followed: the token is for this host only
		http: &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

func loopbackHost(h string) bool { return h == "127.0.0.1" || h == "localhost" || h == "::1" }

// apiError is an answer that wasn't a yes.
type apiError struct {
	Status int
	What   string
	// how long GitHub asked to be left alone for
	Wait time.Duration
}

func (e *apiError) Error() string { return fmt.Sprintf("%s: GitHub answered %d", e.What, e.Status) }

func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// jwt says "I'm the app", for ten minutes, to get a token with.
func (g *GitHub) jwt() (string, error) {
	enc := base64.RawURLEncoding
	now := g.now()
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(8 * time.Minute).Unix(), "iss": g.appID,
	})
	text := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, g.key, crypto.SHA256, sum[:])
	return text + "." + enc.EncodeToString(sig), err
}

// auth is an installation token, good for an hour, for this repository only.
func (g *GitHub) auth(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && g.now().Before(g.expires.Add(-5*time.Minute)) {
		return g.token, nil
	}
	jwt, err := g.jwt()
	if err != nil {
		return "", err
	}
	var inst struct {
		ID int64 `json:"id"`
	}
	if err := g.do(ctx, jwt, "GET", g.api+"/repos/"+g.repo+"/installation", nil, "", &inst); err != nil {
		return "", fmt.Errorf("finding the app's installation: %w", err)
	}
	_, name, _ := strings.Cut(g.repo, "/")
	body, _ := json.Marshal(map[string]any{
		"repositories": []string{name},
		"permissions":  map[string]string{"issues": "write", "contents": "write"},
	})
	var tok struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	address := fmt.Sprintf("%s/app/installations/%d/access_tokens", g.api, inst.ID)
	if err := g.do(ctx, jwt, "POST", address, body, "application/json", &tok); err != nil {
		return "", fmt.Errorf("signing in: %w", err)
	}
	g.token, g.expires = tok.Token, tok.Expires
	return g.token, nil
}

// call is a request about the repository, path starting after its name.
func (g *GitHub) call(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		body, _ = json.Marshal(in)
	}
	return g.signed(ctx, method, g.api+"/repos/"+g.repo+path, body, "application/json", out)
}

func (g *GitHub) signed(ctx context.Context, method, address string, body []byte, kind string, out any) error {
	token, err := g.auth(ctx)
	if err != nil {
		return err
	}
	err = g.do(ctx, token, method, address, body, kind, out)
	if statusOf(err) == http.StatusUnauthorized {
		// taken back early: the next try gets a new one
		g.mu.Lock()
		g.token = ""
		g.mu.Unlock()
	}
	return err
}

func (g *GitHub) do(ctx context.Context, token, method, address string, body []byte, kind string, out any) error {
	what := method
	if u, err := url.Parse(address); err == nil {
		what += " " + u.Path
	}
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "band3-reports")
	if body != nil {
		req.Header.Set("Content-Type", kind)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return &apiError{Status: resp.StatusCode, What: what, Wait: g.wait(resp)}
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

func (g *GitHub) wait(resp *http.Response) time.Duration {
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if at, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(0, time.Unix(at, 0).Sub(g.now()))
		}
	}
	return 0
}

type label struct {
	Name string `json:"name"`
}

type issue struct {
	Number      int        `json:"number"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	State       string     `json:"state"`
	StateReason string     `json:"state_reason"`
	ClosedAt    *time.Time `json:"closed_at"`
	Comments    int        `json:"comments"`
	Labels      []label    `json:"labels"`
	PullRequest any        `json:"pull_request"`
}

func (g *GitHub) getIssue(ctx context.Context, n int) (*issue, error) {
	var i issue
	return &i, g.call(ctx, "GET", fmt.Sprintf("/issues/%d", n), nil, &i)
}

func (g *GitHub) createIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	var i issue
	err := g.call(ctx, "POST", "/issues", map[string]any{"title": title, "body": body, "labels": labels}, &i)
	return i.Number, err
}

func (g *GitHub) updateIssue(ctx context.Context, n int, change map[string]any) error {
	return g.call(ctx, "PATCH", fmt.Sprintf("/issues/%d", n), change, nil)
}

func (g *GitHub) comment(ctx context.Context, n int, body string) error {
	return g.call(ctx, "POST", fmt.Sprintf("/issues/%d/comments", n), map[string]string{"body": body}, nil)
}

// issues, the newest first, a page of 100 at a time until each says stop.
func (g *GitHub) issues(ctx context.Context, query string, each func(*issue) (more bool)) error {
	for page := 1; ; page++ {
		var got []issue
		path := fmt.Sprintf("/issues?state=all&sort=created&direction=desc&per_page=100&page=%d%s", page, query)
		if err := g.call(ctx, "GET", path, nil, &got); err != nil {
			return err
		}
		for i := range got {
			if got[i].PullRequest == nil && !each(&got[i]) {
				return nil
			}
		}
		if len(got) < 100 {
			return nil
		}
	}
}

// comments' texts on issue n since a time (its zero value: all).
func (g *GitHub) comments(ctx context.Context, n int, since time.Time) ([]string, error) {
	var out []string
	for page := 1; ; page++ {
		path := fmt.Sprintf("/issues/%d/comments?per_page=100&page=%d", n, page)
		if !since.IsZero() {
			path += "&since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
		}
		var got []struct {
			Body string `json:"body"`
		}
		if err := g.call(ctx, "GET", path, nil, &got); err != nil {
			return nil, err
		}
		for _, c := range got {
			out = append(out, c.Body)
		}
		if len(got) < 100 {
			return out, nil
		}
	}
}

type release struct {
	ID        int64  `json:"id"`
	Tag       string `json:"tag_name"`
	UploadURL string `json:"upload_url"`
}

type asset struct {
	ID      int64     `json:"id"`
	Name    string    `json:"name"`
	State   string    `json:"state"`
	Size    int64     `json:"size"`
	URL     string    `json:"browser_download_url"`
	Created time.Time `json:"created_at"`
}

// release of that tag, made if there isn't one.
func (g *GitHub) release(ctx context.Context, tag string) (*release, error) {
	var r release
	err := g.call(ctx, "GET", "/releases/tags/"+url.PathEscape(tag), nil, &r)
	if statusOf(err) != http.StatusNotFound {
		return &r, err
	}
	err = g.call(ctx, "POST", "/releases", map[string]any{
		"tag_name": tag, "name": "Files of " + strings.TrimPrefix(tag, "files-"),
		"body":       "The zips of the reports that came in this month. Each is deleted after 90 days.",
		"prerelease": true, "make_latest": "false",
	}, &r)
	return &r, err
}

func (g *GitHub) releases(ctx context.Context) ([]release, error) {
	var out []release
	for page := 1; ; page++ {
		var got []release
		if err := g.call(ctx, "GET", fmt.Sprintf("/releases?per_page=100&page=%d", page), nil, &got); err != nil {
			return nil, err
		}
		out = append(out, got...)
		if len(got) < 100 {
			return out, nil
		}
	}
}

func (g *GitHub) assets(ctx context.Context, releaseID int64) ([]asset, error) {
	var out []asset
	for page := 1; ; page++ {
		var got []asset
		path := fmt.Sprintf("/releases/%d/assets?per_page=100&page=%d", releaseID, page)
		if err := g.call(ctx, "GET", path, nil, &got); err != nil {
			return nil, err
		}
		out = append(out, got...)
		if len(got) < 100 {
			return out, nil
		}
	}
}

func (g *GitHub) deleteAsset(ctx context.Context, id int64) error {
	return g.call(ctx, "DELETE", fmt.Sprintf("/releases/assets/%d", id), nil, nil)
}

// upload puts a file on a release. One of the same name that's all there is it,
// from a try whose answer never came; half of one is deleted and sent again.
func (g *GitHub) upload(ctx context.Context, r *release, name string, data []byte) (*asset, error) {
	address, _, _ := strings.Cut(r.UploadURL, "{")
	u, err := url.Parse(address)
	own, _ := url.Parse(g.api)
	// the token goes nowhere but to GitHub
	if err != nil || (u.Host != own.Host && (u.Scheme != "https" || u.Host != "uploads.github.com")) {
		return nil, fmt.Errorf("an upload address that isn't GitHub's: %q", address)
	}
	address += "?name=" + url.QueryEscape(name)
	var a asset
	err = g.signed(ctx, "POST", address, data, "application/zip", &a)
	if statusOf(err) != http.StatusUnprocessableEntity {
		return &a, err
	}
	there, listErr := g.assets(ctx, r.ID)
	if listErr != nil {
		return nil, listErr
	}
	for i := range there {
		if there[i].Name != name {
			continue
		}
		if there[i].State == "uploaded" && there[i].Size == int64(len(data)) {
			return &there[i], nil
		}
		if err := g.deleteAsset(ctx, there[i].ID); err != nil {
			return nil, err
		}
		a = asset{}
		return &a, g.signed(ctx, "POST", address, data, "application/zip", &a)
	}
	return nil, err
}
