// Package reports takes the bug reports band3 sends and passes each on to a
// private GitHub repository: its zip as a release's file, and an issue linking
// it. Reports wait on disk until GitHub has them.
//
// Everything in a report was written by a stranger. It's checked before it's
// taken, never unpacked to disk, and shown in issues only as text.
package reports

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxZip is how big a report may be; band3 (src/bug_report_files.h) and Caddy
// (site/Caddyfile) have the same number.
const MaxZip = 2_000_000

const (
	maxUnpacked = 32 << 20
	maxJSON     = 64 << 10
	maxWhat     = 4000
	maxContact  = 200
	// how much of crash.txt is read for the issue
	maxCrash = 256 << 10
)

// the files a report may have, and nothing else
var fileNames = map[string]bool{
	"report.json": true, "band3.log": true, "crash.txt": true, "crash.dmp": true, "settings.txt": true,
}

// Report is a zip's report.json, with the text of its crash report.
type Report struct {
	Format int `json:"format"`
	// the one band3 made it with, the same when it's sent again
	ID       string `json:"id"`
	What     string `json:"what"`
	Contact  string `json:"contact"`
	Build    string `json:"build"`
	OS       string `json:"os"`
	Renderer string `json:"renderer"`
	GPU      string `json:"gpu"`
	From     string `json:"from"`
	Run      string `json:"run"`
	// a crash's; empty for a bug
	Crash     string `json:"crash"`
	Signature string `json:"signature"`

	CrashText string `json:"-"`
}

var (
	idPattern        = regexp.MustCompile(`^[0-9a-f]{32}$`)
	kindPattern      = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	signaturePattern = regexp.MustCompile(`^[a-z0-9-]{1,40}(:[0-9A-F]{8}){3}$`)
	buildDate        = regexp.MustCompile(`^nightly-(20\d{6})-`)
)

// IsCrash is whether it's a crash's report rather than a bug's.
func (r *Report) IsCrash() bool { return r.Crash != "" }

// BuildDate is the day its nightly build was made; ok is false for a build
// whose name doesn't say.
func (r *Report) BuildDate() (time.Time, bool) {
	m := buildDate.FindStringSubmatch(r.Build)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102", m[1])
	return t, err == nil
}

// Parse checks a zip band3 sent and reads what an issue needs from it. The
// error says what's wrong with it.
func Parse(data []byte) (*Report, error) {
	if len(data) > MaxZip {
		return nil, errors.New("too big")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, errors.New("not a zip")
	}
	if len(zr.File) > len(fileNames) {
		return nil, errors.New("too many files")
	}
	seen := map[string]bool{}
	left := int64(maxUnpacked)
	var info, crash []byte
	for _, f := range zr.File {
		if !fileNames[f.Name] || seen[f.Name] {
			return nil, errors.New("a file it shouldn't have")
		}
		seen[f.Name] = true
		if f.Method != zip.Store && f.Method != zip.Deflate {
			return nil, errors.New("a file packed another way")
		}
		rc, err := f.Open()
		if err != nil {
			return nil, errors.New("a damaged file")
		}
		var keep limited
		switch f.Name {
		case "report.json":
			keep.max = maxJSON + 1
		case "crash.txt":
			keep.max = maxCrash
		}
		// all of it is read, which checks its checksum, and counted as it
		// comes: the size a zip gives may be a lie
		n, err := io.Copy(&keep, io.LimitReader(rc, left+1))
		rc.Close()
		if err != nil {
			return nil, errors.New("a damaged file")
		}
		if left -= n; left < 0 {
			return nil, errors.New("too big unpacked")
		}
		switch f.Name {
		case "report.json":
			info = keep.data
		case "crash.txt":
			crash = keep.data
		}
	}
	if info == nil {
		return nil, errors.New("no report.json")
	}
	if len(info) > maxJSON || !utf8.Valid(info) {
		return nil, errors.New("a bad report.json")
	}
	var r Report
	if err := json.Unmarshal(info, &r); err != nil {
		return nil, errors.New("a bad report.json")
	}
	r.CrashText = strings.ToValidUTF8(string(crash), "?")
	return &r, r.check()
}

func (r *Report) check() error {
	switch {
	case r.Format != 1:
		return errors.New("a format this server doesn't know")
	case !idPattern.MatchString(r.ID):
		return errors.New("no ID")
	case strings.TrimSpace(r.What) == "":
		return errors.New("nothing about what happened")
	case utf8.RuneCountInString(r.What) > maxWhat:
		return errors.New("too long a text")
	case utf8.RuneCountInString(r.Contact) > maxContact:
		return errors.New("too long a contact")
	case r.Crash != "" && (len(r.Crash) > 40 || !kindPattern.MatchString(r.Crash)):
		return errors.New("a bad crash kind")
	case r.Signature != "" && (r.Crash == "" || !signaturePattern.MatchString(r.Signature)):
		return errors.New("a bad signature")
	}
	for name, s := range map[string]*string{
		"build": &r.Build, "os": &r.OS, "renderer": &r.Renderer, "gpu": &r.GPU, "from": &r.From, "run": &r.Run,
	} {
		if utf8.RuneCountInString(*s) > 200 {
			return fmt.Errorf("too long a %s", name)
		}
	}
	return nil
}

// limited keeps the first max bytes written to it.
type limited struct {
	data []byte
	max  int
}

func (l *limited) Write(p []byte) (int, error) {
	if room := l.max - len(l.data); room > 0 {
		l.data = append(l.data, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// plain drops what a text shouldn't have: control characters but newlines and
// tabs, and the invisible ones that reorder or hide text.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, strings.ReplaceAll(s, "\r\n", "\n"))
}
