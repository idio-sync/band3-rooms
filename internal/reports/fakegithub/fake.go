// Package fakegithub is as much of GitHub's API as the reports use, kept in
// memory, for the tests and for trying band3 against a relay on one machine.
package fakegithub

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Token is the one it signs an app in with.
const Token = "fake-token"

type Label struct {
	Name string `json:"name"`
}

type Issue struct {
	Number      int        `json:"number"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	State       string     `json:"state"`
	StateReason string     `json:"state_reason"`
	ClosedAt    *time.Time `json:"closed_at"`
	Comments    int        `json:"comments"`
	Labels      []Label    `json:"labels"`

	Said []string `json:"-"`
}

func (i *Issue) LabelNames() []string {
	var out []string
	for _, l := range i.Labels {
		out = append(out, l.Name)
	}
	sort.Strings(out)
	return out
}

type Asset struct {
	ID      int64     `json:"id"`
	Name    string    `json:"name"`
	State   string    `json:"state"`
	Size    int64     `json:"size"`
	URL     string    `json:"browser_download_url"`
	Created time.Time `json:"created_at"`

	Data []byte `json:"-"`
}

type Release struct {
	ID     int64
	Tag    string
	Assets []*Asset
}

// Fake is the server; its fields may be looked at and changed under Lock.
type Fake struct {
	sync.Mutex
	Repo     string
	Issues   []*Issue
	Releases []*Release
	Calls    []string
	// Fail, when set, may answer a request itself: a status, and whether the
	// request is carried out first (an answer that got lost)
	Fail func(method, path string) (status int, carriedOut bool)
	Now  func() time.Time
	next int64
}

func New(repo string) *Fake { return &Fake{Repo: repo, Now: time.Now} }

// KeyPEM makes a private key, as GitHub gives for an app.
func KeyPEM() []byte {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

type discard struct{ h http.Header }

func (d discard) Header() http.Header         { return d.h }
func (d discard) Write(p []byte) (int, error) { return len(p), nil }
func (d discard) WriteHeader(int)             {}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	f.Calls = append(f.Calls, r.Method+" "+r.URL.Path)
	if f.Fail != nil {
		if status, carriedOut := f.Fail(r.Method, r.URL.Path); status != 0 {
			if carriedOut {
				f.serve(discard{http.Header{}}, r)
			}
			w.WriteHeader(status)
			return
		}
	}
	f.serve(w, r)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	say := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if v != nil {
			_ = json.NewEncoder(w).Encode(v)
		}
	}
	body, _ := io.ReadAll(r.Body)
	path := r.URL.Path
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if path == "/repos/"+f.Repo+"/installation" || strings.HasPrefix(path, "/app/installations/") {
		if strings.Count(auth, ".") != 2 {
			say(401, nil)
		} else if strings.HasSuffix(path, "/access_tokens") {
			say(201, map[string]any{"token": Token, "expires_at": f.Now().Add(time.Hour)})
		} else {
			say(200, map[string]any{"id": 7})
		}
		return
	}
	if auth != Token {
		say(401, nil)
		return
	}
	rest, ok := strings.CutPrefix(path, "/repos/"+f.Repo+"/")
	if !ok {
		say(404, nil)
		return
	}
	parts := strings.Split(rest, "/")
	number := func(i int) int64 {
		if i >= len(parts) {
			return 0
		}
		n, _ := strconv.ParseInt(parts[i], 10, 64)
		return n
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
	switch {
	case parts[0] == "issues" && len(parts) == 1 && r.Method == "GET":
		out := []*Issue{}
		want := r.URL.Query().Get("labels")
		for i := len(f.Issues) - 1; i >= 0; i-- {
			if want == "" || slices.Contains(f.Issues[i].LabelNames(), want) {
				out = append(out, f.Issues[i])
			}
		}
		say(200, paged(out, page, per))
	case parts[0] == "issues" && len(parts) == 1 && r.Method == "POST":
		var in struct {
			Title, Body string
			Labels      []string
		}
		_ = json.Unmarshal(body, &in)
		i := &Issue{Number: len(f.Issues) + 1, Title: in.Title, Body: in.Body, State: "open", Labels: []Label{}}
		for _, l := range in.Labels {
			i.Labels = append(i.Labels, Label{l})
		}
		f.Issues = append(f.Issues, i)
		say(201, i)
	case rest == "issues/comments":
		out := []map[string]string{}
		for i := len(f.Issues) - 1; i >= 0; i-- {
			if f.Issues[i] != nil {
				out = append(out, f.comments(f.Issues[i])...)
			}
		}
		say(200, paged(out, page, per))
	case parts[0] == "issues":
		n := int(number(1))
		if n < 1 || n > len(f.Issues) || f.Issues[n-1] == nil {
			say(404, nil)
			return
		}
		i := f.Issues[n-1]
		switch {
		case len(parts) == 2 && r.Method == "GET":
			say(200, i)
		case len(parts) == 2 && r.Method == "PATCH":
			var in struct {
				Body, State *string
				Labels      *[]string
			}
			_ = json.Unmarshal(body, &in)
			if in.Body != nil {
				i.Body = *in.Body
			}
			if in.State != nil {
				if i.State = *in.State; i.State == "open" {
					i.StateReason, i.ClosedAt = "reopened", nil
				}
			}
			if in.Labels != nil {
				i.Labels = nil
				for _, l := range *in.Labels {
					i.Labels = append(i.Labels, Label{l})
				}
			}
			say(200, i)
		case r.Method == "GET":
			say(200, paged(f.comments(i), page, per))
		default:
			var in struct{ Body string }
			_ = json.Unmarshal(body, &in)
			i.Said = append(i.Said, in.Body)
			i.Comments++
			say(201, map[string]any{"id": 1})
		}
	case parts[0] == "releases" && len(parts) == 1 && r.Method == "GET":
		out := []any{}
		for _, rel := range f.Releases {
			out = append(out, f.show(rel, r))
		}
		say(200, paged(out, page, per))
	case parts[0] == "releases" && len(parts) == 1:
		var in struct {
			Tag string `json:"tag_name"`
		}
		_ = json.Unmarshal(body, &in)
		f.next++
		rel := &Release{ID: f.next, Tag: in.Tag}
		f.Releases = append(f.Releases, rel)
		say(201, f.show(rel, r))
	case parts[0] == "releases" && parts[1] == "tags":
		for _, rel := range f.Releases {
			if rel.Tag == parts[2] {
				say(200, f.show(rel, r))
				return
			}
		}
		say(404, nil)
	case parts[0] == "releases" && parts[1] == "assets":
		for _, rel := range f.Releases {
			for i, a := range rel.Assets {
				if a.ID != number(2) {
					continue
				}
				if r.Method == "DELETE" {
					rel.Assets = slices.Delete(rel.Assets, i, i+1)
					say(204, nil)
				} else {
					_, _ = w.Write(a.Data)
				}
				return
			}
		}
		say(404, nil)
	case parts[0] == "releases" && len(parts) == 3 && parts[2] == "assets":
		for _, rel := range f.Releases {
			if rel.ID != number(1) {
				continue
			}
			if r.Method == "GET" {
				say(200, paged(append([]*Asset{}, rel.Assets...), page, per))
				return
			}
			name := r.URL.Query().Get("name")
			if slices.ContainsFunc(rel.Assets, func(a *Asset) bool { return a.Name == name }) {
				say(422, nil)
				return
			}
			f.next++
			a := &Asset{
				ID: f.next, Name: name, State: "uploaded", Size: int64(len(body)), Created: f.Now(), Data: body,
				URL: fmt.Sprintf("https://github.com/%s/releases/download/%s/%s", f.Repo, rel.Tag, name),
			}
			rel.Assets = append(rel.Assets, a)
			say(201, a)
			return
		}
		say(404, nil)
	default:
		say(404, nil)
	}
}

func (f *Fake) comments(i *Issue) []map[string]string {
	out := []map[string]string{}
	for _, s := range i.Said {
		out = append(out, map[string]string{
			"body": s, "created_at": f.Now().UTC().Format(time.RFC3339),
			"issue_url": fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", f.Repo, i.Number),
		})
	}
	return out
}

func (f *Fake) show(rel *Release, r *http.Request) map[string]any {
	return map[string]any{
		"id": rel.ID, "tag_name": rel.Tag, "assets": rel.Assets,
		"upload_url": fmt.Sprintf("http://%s/repos/%s/releases/%d/assets{?name,label}", r.Host, f.Repo, rel.ID),
	}
}

func paged[T any](all []T, page, per int) []T {
	if per < 1 {
		per = 30
	}
	from := min(len(all), max(0, page-1)*per)
	return all[from:min(len(all), from+per)]
}
