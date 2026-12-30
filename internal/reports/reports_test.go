package reports

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/idio-sync/band3-rooms/internal/reports/fakegithub"
)

const repo = "someone/private-reports"

var appKey = sync.OnceValue(fakegithub.KeyPEM)

type entry struct{ name, data string }

func zipOf(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, e := range entries {
		f, err := w.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte(e.data))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

var ids int

func bug(what string) map[string]any {
	ids++
	return map[string]any{
		"format": 1, "id": fmt.Sprintf("%032x", ids), "what": what, "build": "nightly-20270102-abcdef0",
		"os": "Windows", "renderer": "native", "gpu": "Some GPU", "from": "pause menu", "run": "20270102-101010-1",
	}
}

const signature = "access-violation:82803F00:825381C0:82270080"

func crash(build string) map[string]any {
	r := bug("it closed")
	r["crash"], r["signature"], r["build"] = "access-violation", signature, build
	return r
}

const crashText = `=== band3 x | band3.exe 0 ===
[crash-trace] an earlier one
  #00 old.exe+0x1
[crash-trace] unhandled exception: access violation (0xC0000005), read of 0x1
  #00 guest 0x82803F00 (band3.exe+0x30E1C49)
  #01 guest 0x825381C0 (band3.exe+0x225116A)
Minidump: x.dmp
`

func packed(t *testing.T, r map[string]any) []byte {
	t.Helper()
	info, _ := json.Marshal(r)
	entries := []entry{{"report.json", string(info)}, {"band3.log", "a log\n"}}
	if r["crash"] != nil {
		entries = append(entries, entry{"crash.txt", crashText})
	}
	return zipOf(t, entries...)
}

// rig is a service, a fake GitHub, and a clock both go by.
type rig struct {
	*testing.T
	dir     string
	fake    *fakegithub.Fake
	api     *httptest.Server
	service *Service
	clock   time.Time
	limits  Limits
	logged  []string
}

func newRig(t *testing.T) *rig {
	r := &rig{T: t, dir: t.TempDir(), fake: fakegithub.New(repo), limits: DefaultLimits(),
		clock: time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)}
	r.limits.PerDay = 1000
	r.fake.Now = func() time.Time { return r.clock }
	r.api = httptest.NewServer(r.fake)
	t.Cleanup(r.api.Close)
	r.restart()
	return r
}

func (r *rig) restart() {
	r.Helper()
	g, err := NewGitHub(r.api.URL, repo, "123", appKey())
	if err != nil {
		r.Fatal(err)
	}
	s, err := Open(r.dir, g, r.limits, func(l string) { r.logged = append(r.logged, l) })
	if err != nil {
		r.Fatal(err)
	}
	s.now = func() time.Time { return r.clock }
	g.now = s.now
	r.service = s
}

func (r *rig) post(data []byte, from string) (int, map[string]string) {
	r.Helper()
	req := httptest.NewRequest("POST", "/reports", bytes.NewReader(data))
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("X-Forwarded-For", from)
	w := httptest.NewRecorder()
	r.service.Handler().ServeHTTP(w, req)
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		r.Fatalf("answer %d %q: %v", w.Code, w.Body, err)
	}
	return w.Code, out
}

func (r *rig) take(data []byte) string {
	r.Helper()
	code, out := r.post(data, "203.0.113.5")
	if code != 202 || !numberPattern.MatchString(out["number"]) {
		r.Fatalf("answer %d %v", code, out)
	}
	return out["number"]
}

func (r *rig) pass() { r.Helper(); r.service.pass(context.Background()) }

func (r *rig) waiting(want int) {
	r.Helper()
	if got := r.service.Waiting(); got != want {
		r.Fatalf("%d waiting, want %d; log: %q", got, want, r.logged)
	}
}

func (r *rig) files() (names []string) {
	for _, rel := range r.fake.Releases {
		for _, a := range rel.Assets {
			names = append(names, rel.Tag+"/"+a.Name)
		}
	}
	return names
}

func TestBugBecomesAnIssue(t *testing.T) {
	r := newRig(t)
	report := bug("The drums stopped\nhalfway through")
	report["contact"] = "someone#1"
	data := packed(t, report)
	number := r.take(data)
	r.waiting(1)
	r.pass()
	r.waiting(0)
	if len(r.fake.Issues) != 1 {
		t.Fatalf("%d issues", len(r.fake.Issues))
	}
	i := r.fake.Issues[0]
	if i.Title != "Bug: The drums stopped" {
		t.Errorf("title %q", i.Title)
	}
	if got := strings.Join(i.LabelNames(), " "); got != "bug new windows" {
		t.Errorf("labels %q", got)
	}
	for _, want := range []string{"halfway through", "someone#1", number + ".zip", "`Some GPU`", "`nightly-20270102-abcdef0`"} {
		if !strings.Contains(i.Body, want) {
			t.Errorf("the issue lacks %q:\n%s", want, i.Body)
		}
	}
	if got := r.files(); !slices.Equal(got, []string{"files-2027-01/" + number + ".zip"}) {
		t.Errorf("files %v", got)
	}
	if !bytes.Equal(r.fake.Releases[0].Assets[0].Data, data) {
		t.Error("the zip changed on the way")
	}
	if left, _ := os.ReadDir(filepath.Join(r.dir, "queue")); len(left) != 0 {
		t.Errorf("left in the queue: %v", left)
	}
}

func TestSentAgainIsTheSameReport(t *testing.T) {
	r := newRig(t)
	r.limits.PerDay = 1
	r.restart()
	data := packed(t, bug("once"))
	number := r.take(data)
	if again := r.take(data); again != number {
		t.Errorf("%s, then %s", number, again)
	}
	r.pass()
	if again := r.take(data); again != number {
		t.Errorf("after it was passed on: %s, then %s", number, again)
	}
	r.restart()
	if again := r.take(data); again != number {
		t.Errorf("after a restart: %s, then %s", number, again)
	}
	r.waiting(0)
	if len(r.fake.Issues) != 1 {
		t.Errorf("%d issues", len(r.fake.Issues))
	}
}

func TestBadReports(t *testing.T) {
	good, _ := json.Marshal(bug("x"))
	with := func(change func(map[string]any)) []byte {
		m := bug("x")
		change(m)
		return packed(t, m)
	}
	lying := packed(t, bug("x"))
	// the central directory's size of the first file, made small
	at := bytes.Index(lying, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(lying[at+24:], 1)
	damaged := zipOf(t, entry{"report.json", string(good)}, entry{"band3.log", strings.Repeat("log", 1000)})
	damaged[bytes.Index(damaged, []byte("band3.log"))+20] ^= 0xFF

	for name, data := range map[string][]byte{
		"not a zip":       []byte("hello"),
		"empty":           {},
		"no report":       zipOf(t, entry{"band3.log", "x"}),
		"another file":    zipOf(t, entry{"report.json", string(good)}, entry{"run.exe", "x"}),
		"a folder":        zipOf(t, entry{"report.json", string(good)}, entry{"../band3.log", "x"}),
		"twice":           zipOf(t, entry{"report.json", string(good)}, entry{"report.json", string(good)}),
		"a bomb":          zipOf(t, entry{"report.json", string(good)}, entry{"band3.log", strings.Repeat("\x00", maxUnpacked+1)}),
		"a lying size":    lying,
		"damaged":         damaged,
		"not JSON":        zipOf(t, entry{"report.json", "{"}),
		"huge JSON":       zipOf(t, entry{"report.json", string(good) + strings.Repeat(" ", maxJSON)}),
		"not UTF-8":       zipOf(t, entry{"report.json", strings.Replace(string(good), "Some GPU", "\xff\xfe", 1)}),
		"no format":       with(func(m map[string]any) { delete(m, "format") }),
		"a later format":  with(func(m map[string]any) { m["format"] = 2 }),
		"no ID":           with(func(m map[string]any) { delete(m, "id") }),
		"an ID as a path": with(func(m map[string]any) { m["id"] = "../../x" }),
		"nothing said":    with(func(m map[string]any) { m["what"] = " \n" }),
		"too much said":   with(func(m map[string]any) { m["what"] = strings.Repeat("é", maxWhat+1) }),
		"a long contact":  with(func(m map[string]any) { m["contact"] = strings.Repeat("x", maxContact+1) }),
		"a long build":    with(func(m map[string]any) { m["build"] = strings.Repeat("x", 201) }),
		"a bad kind":      with(func(m map[string]any) { m["crash"] = "Oh no --> @x" }),
		"a bad signature": with(func(m map[string]any) { m["crash"], m["signature"] = "abort", "abort:x:y:z" }),
		"a bug signed":    with(func(m map[string]any) { m["signature"] = signature }),
	} {
		r := newRig(t)
		if code, out := r.post(data, "203.0.113.5"); code != 400 || out["error"] == "" {
			t.Errorf("%s: %d %v", name, code, out)
		}
		r.waiting(0)
	}
}

func TestMostThatFits(t *testing.T) {
	m := bug(strings.Repeat("é", maxWhat))
	m["contact"] = strings.Repeat("x", maxContact)
	newRig(t).take(packed(t, m))
}

func TestTooBig(t *testing.T) {
	r := newRig(t)
	big := make([]byte, MaxZip+1)
	if code, _ := r.post(big, "203.0.113.5"); code != 413 {
		t.Errorf("with its length: %d", code)
	}
	req := httptest.NewRequest("POST", "/reports", io.MultiReader(bytes.NewReader(big)))
	req.ContentLength = -1
	w := httptest.NewRecorder()
	r.service.Handler().ServeHTTP(w, req)
	if w.Code != 413 {
		t.Errorf("without: %d", w.Code)
	}
}

func TestPerDay(t *testing.T) {
	r := newRig(t)
	r.limits.PerDay = 2
	r.restart()
	send := func(from string) int { code, _ := r.post(packed(t, bug("x")), from); return code }
	for i, want := range []int{202, 202, 429} {
		if got := send("203.0.113.5"); got != want {
			t.Errorf("report %d: %d, want %d", i+1, got, want)
		}
	}
	// what a client says its address is comes before what Caddy adds
	if got := send("198.51.100.1, 203.0.113.5"); got != 429 {
		t.Errorf("behind a made-up address: %d", got)
	}
	if got := send("203.0.113.6"); got != 202 {
		t.Errorf("another address: %d", got)
	}
	send("2001:db8:1:2::1")
	send("2001:db8:1:2::2")
	if got := send("2001:db8:1:2:3::3"); got != 429 {
		t.Errorf("the same IPv6 network: %d", got)
	}
	// a bad one doesn't use up the day
	if code, _ := r.post([]byte("x"), "192.0.2.1"); code != 400 {
		t.Error(code)
	}
	if a, b := send("192.0.2.1"), send("192.0.2.1"); a != 202 || b != 202 {
		t.Error("a refused report was counted", a, b)
	}
	r.clock = r.clock.Add(25 * time.Hour)
	if got := send("203.0.113.5"); got != 202 {
		t.Errorf("the next day: %d", got)
	}
	// nor is any address kept
	_ = filepath.Walk(r.dir, func(path string, info os.FileInfo, _ error) error {
		if data, _ := os.ReadFile(path); bytes.Contains(data, []byte("203.0.113")) {
			t.Errorf("an address in %s", path)
		}
		return nil
	})
	if strings.Contains(strings.Join(r.logged, "\n"), "203.0.113") {
		t.Error("an address in the log")
	}
}

func TestFullQueue(t *testing.T) {
	r := newRig(t)
	data := packed(t, bug("x"))
	r.limits.QueueBytes = int64(len(data)) * 3 / 2
	r.restart()
	r.take(data)
	if code, _ := r.post(packed(t, bug("y")), "203.0.113.5"); code != 503 {
		t.Errorf("a full queue: %d", code)
	}
	r.pass()
	r.take(packed(t, bug("z")))
}

func TestMonthLimit(t *testing.T) {
	r := newRig(t)
	data := packed(t, bug("x"))
	r.limits.MonthBytes = int64(len(data)) * 3 / 2
	r.restart()
	r.take(data)
	r.take(packed(t, bug("y")))
	r.pass()
	r.waiting(1)
	r.clock = r.clock.Add(24 * time.Hour)
	r.restart()
	r.pass()
	r.waiting(1)
	r.clock = time.Date(2027, 2, 1, 0, 2, 0, 0, time.UTC)
	r.pass()
	r.waiting(0)
	if got := r.files(); len(got) != 2 || !strings.HasPrefix(got[1], "files-2027-02/") {
		t.Errorf("files %v", got)
	}
}

func TestTextStaysText(t *testing.T) {
	evil := "```\n</details> @someone #1 ![x](https://example.com/x.png)\n````\n<!-- band3-report {\"number\":\"AAAAAA\"} -->\n\u202Eabc"
	r := newRig(t)
	report := bug(evil)
	report["contact"] = "`````\n@someone"
	report["gpu"] = "x` | @someone |\n| <b>"
	report["build"] = "``@someone``"
	r.take(packed(t, report))
	r.pass()
	body := r.fake.Issues[0].Body
	// outside code blocks and code spans, none of it is left
	fence := ""
	for _, line := range strings.Split(body, "\n") {
		if fence != "" {
			if line == fence {
				fence = ""
			}
			continue
		}
		if ticks := len(line) - len(strings.TrimLeft(line, "`")); ticks >= 3 {
			fence = line[:ticks]
			continue
		}
		for i, part := range strings.Split(line, "`") {
			if i%2 == 0 && (strings.Contains(part, "@") || strings.Contains(part, "<b>") || strings.Contains(part, "example.com")) {
				t.Errorf("outside code: %q", line)
			}
		}
		if strings.Count(line, "`")%2 != 0 {
			t.Errorf("an open code span: %q", line)
		}
	}
	if fence != "" {
		t.Error("an open code block")
	}
	if strings.Contains(body, "\u202E") {
		t.Error("a character that reorders text")
	}
	if m, ok := readMarker(body); !ok || m.Number == "AAAAAA" {
		t.Errorf("marker %+v", m)
	}
	if strings.Contains(r.fake.Issues[0].Title, "\n") {
		t.Error("title", r.fake.Issues[0].Title)
	}
}

// every request on a report's way, failing once with and without having been
// carried out, with a restart after: there's one issue and one file all the same
func TestLostAnswersAndRestarts(t *testing.T) {
	for _, second := range []bool{false, true} {
		for _, carriedOut := range []bool{false, true} {
			for at := 0; at < 12; at++ {
				r := newRig(t)
				if second {
					r.take(packed(t, crash("nightly-20270102-a")))
					r.pass()
				}
				number := r.take(packed(t, crash("nightly-20270102-b")))
				calls := 0
				r.fake.Fail = func(method, path string) (int, bool) {
					calls++
					if calls == at+1 {
						return 502, carriedOut
					}
					return 0, false
				}
				r.pass()
				r.restart()
				r.clock = r.clock.Add(2 * time.Hour)
				r.pass()
				name := fmt.Sprintf("second %v, carried out %v, request %d", second, carriedOut, at)
				if r.service.Waiting() != 0 {
					t.Fatalf("%s: still waiting: %q", name, r.logged)
				}
				want := 1
				if second {
					want = 2
				}
				if len(r.fake.Issues) != 1 || len(r.files()) != want {
					t.Errorf("%s: %d issues, files %v", name, len(r.fake.Issues), r.files())
				}
				i := r.fake.Issues[0]
				m, _ := readMarker(i.Body)
				if m.Count != want || i.Comments != want-1 || (second && m.Last != number) {
					t.Errorf("%s: %d comments, %+v", name, i.Comments, m)
				}
			}
		}
	}
}

func TestRepeats(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 14; i++ {
		r.take(packed(t, crash(fmt.Sprintf("nightly-20270102-%07x", i))))
		r.pass()
	}
	r.waiting(0)
	if len(r.fake.Issues) != 1 {
		t.Fatalf("%d issues", len(r.fake.Issues))
	}
	i := r.fake.Issues[0]
	if i.Title != "Crash: access violation at 82803F00" {
		t.Errorf("title %q", i.Title)
	}
	if i.Comments != 10 || len(r.files()) != 11 {
		t.Errorf("%d comments, %d files", i.Comments, len(r.files()))
	}
	if !strings.Contains(i.Body, "**Seen 14 times**, last on `nightly-20270102-000000d`.") || strings.Count(i.Body, "Seen") != 1 {
		t.Errorf("body:\n%s", i.Body)
	}
	if !strings.Contains(i.Body, "unhandled exception") || strings.Contains(i.Body, "old.exe") {
		t.Errorf("not the last trace:\n%s", i.Body)
	}
}

// A crash in band3's own code has a hash where one in the game's has an address.
func TestCrashTitles(t *testing.T) {
	for signature, want := range map[string]string{
		"access-violation:82803F00:F0E887F8:00000000": "Crash: access violation at 82803F00",
		"access-violation:FF80C0B1:F0E887F8:82270080": "Crash: access violation in band3 (FF80C0B1)",
		"": "Crash: access violation",
	} {
		if got := title(&Report{Crash: "access-violation", Signature: signature}); got != want {
			t.Errorf("%q: %q", signature, got)
		}
		if signature != "" && !signaturePattern.MatchString(signature) {
			t.Errorf("%q is refused", signature)
		}
	}
}

func TestCrashWithoutSignature(t *testing.T) {
	r := newRig(t)
	for range 2 {
		c := crash("x")
		delete(c, "signature")
		r.take(packed(t, c))
	}
	r.pass()
	if len(r.fake.Issues) != 2 || r.fake.Issues[0].Title != "Crash: access violation" {
		t.Errorf("%d issues, %q", len(r.fake.Issues), r.fake.Issues[0].Title)
	}
}

func TestClosedCrash(t *testing.T) {
	closed := time.Date(2027, 1, 5, 18, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		reason, build string
		reopens       bool
	}{
		{"completed", "nightly-20270106-abc", true},
		{"completed", "nightly-20270105-abc", false}, // may be from before that day's fix
		{"completed", "nightly-20270101-abc", false},
		{"completed", "v1.2-3-gabc", false},
		{"not_planned", "nightly-20270106-abc", false},
		{"duplicate", "nightly-20270106-abc", false},
	} {
		r := newRig(t)
		r.take(packed(t, crash("nightly-20270101-a")))
		r.pass()
		i := r.fake.Issues[0]
		i.State, i.StateReason, i.ClosedAt = "closed", c.reason, &closed
		i.Labels = []fakegithub.Label{{Name: "crash"}, {Name: "keep-files"}}
		r.clock = closed.Add(48 * time.Hour)
		r.take(packed(t, crash(c.build)))
		r.pass()
		r.waiting(0)
		wantState, wantLabels, wantComments := "closed", "crash keep-files", 0
		if c.reopens {
			wantState, wantLabels, wantComments = "open", "crash keep-files regressed", 1
		}
		if got := strings.Join(i.LabelNames(), " "); i.State != wantState || got != wantLabels || i.Comments != wantComments {
			t.Errorf("%s, %s: %s, %q, %d comments", c.reason, c.build, i.State, got, i.Comments)
		}
		if m, _ := readMarker(i.Body); m.Count != 2 || len(r.fake.Issues) != 1 {
			t.Errorf("%s, %s: %+v, %d issues", c.reason, c.build, m, len(r.fake.Issues))
		}
	}
}

func TestDeletedAndEditedIssues(t *testing.T) {
	r := newRig(t)
	r.take(packed(t, crash("a")))
	r.pass()
	r.fake.Issues[0].Body = "Rewritten by hand."
	r.take(packed(t, crash("b")))
	r.pass()
	if b := r.fake.Issues[0].Body; !strings.Contains(b, "Seen 2 times") || !strings.HasSuffix(b, "Rewritten by hand.") {
		t.Errorf("body:\n%s", b)
	}
	r.fake.Issues[0] = nil
	r.take(packed(t, crash("c")))
	r.pass()
	r.waiting(0)
	if len(r.fake.Issues) != 2 || r.fake.Issues[1] == nil {
		t.Error("no new issue after the old one was deleted")
	}
}

func TestLostState(t *testing.T) {
	r := newRig(t)
	r.take(packed(t, crash("a")))
	r.pass()
	for _, lose := range []func(string) error{os.Remove, func(p string) error { return os.WriteFile(p, []byte("{oops"), 0o600) }} {
		if err := lose(filepath.Join(r.dir, "state.json")); err != nil {
			t.Fatal(err)
		}
		r.restart()
		r.take(packed(t, crash("b")))
		r.pass()
		r.waiting(0)
	}
	if len(r.fake.Issues) != 1 || r.fake.Issues[0].Comments != 2 {
		t.Errorf("%d issues, %d comments", len(r.fake.Issues), r.fake.Issues[0].Comments)
	}
}

func TestHalfWrittenQueue(t *testing.T) {
	r := newRig(t)
	number := r.take(packed(t, bug("whole")))
	q := filepath.Join(r.dir, "queue")
	for _, name := range []string{"AAAAAA.zip", "BBBBBB.json", "CCCCCC.zip.tmp"} {
		if err := os.WriteFile(filepath.Join(q, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.restart()
	r.waiting(1)
	left, _ := os.ReadDir(q)
	if len(left) != 2 || left[0].Name() != number+".json" {
		t.Errorf("left: %v", left)
	}
	r.pass()
	r.waiting(0)
}

func TestOneStuckReportHoldsUpNothing(t *testing.T) {
	r := newRig(t)
	stuck := r.take(packed(t, bug("stuck")))
	r.fake.Fail = func(method, path string) (int, bool) {
		if method == "POST" && strings.HasSuffix(path, "/assets") && r.service.queue.waiting[stuck].Tries == 0 && r.service.Waiting() == 2 {
			return 500, false
		}
		return 0, false
	}
	r.clock = r.clock.Add(time.Second)
	r.take(packed(t, bug("fine")))
	r.pass()
	if len(r.fake.Issues) != 1 {
		t.Errorf("%d issues", len(r.fake.Issues))
	}
	r.waiting(1)
	r.clock = r.clock.Add(2 * time.Minute)
	r.pass()
	r.waiting(0)
}

func TestRetryAfterIsHeeded(t *testing.T) {
	s := &Service{now: time.Now}
	if d := s.delay(1, &apiError{Status: 429, Wait: time.Hour}); d != time.Hour {
		t.Error(d)
	}
	if a, b, c := s.delay(1, io.EOF), s.delay(4, io.EOF), s.delay(50, io.EOF); a != time.Minute || b != 8*time.Minute || c != 6*time.Hour {
		t.Error(a, b, c)
	}
}

func TestSaysWhenReportsWait(t *testing.T) {
	r := newRig(t)
	r.limits.MonthBytes = 1
	r.restart()
	r.take(packed(t, bug("x")))
	r.pass()
	if len(r.fake.Issues) != 0 {
		t.Fatal("too soon")
	}
	r.clock = r.clock.Add(25 * time.Hour)
	r.pass()
	r.restart()
	r.pass()
	if len(r.fake.Issues) != 1 || r.fake.Issues[0].Title != "Reports are waiting on the VM" {
		t.Errorf("%d issues", len(r.fake.Issues))
	}
}

func TestSweep(t *testing.T) {
	r := newRig(t)
	plainBug := r.take(packed(t, bug("goes")))
	r.pass()
	keptBug := r.take(packed(t, bug("stays")))
	r.pass()
	r.fake.Issues[1].Labels = append(r.fake.Issues[1].Labels, fakegithub.Label{Name: keepLabel})
	r.take(packed(t, crash("a")))
	r.pass()
	inComment := r.take(packed(t, crash("b")))
	r.pass()
	r.fake.Issues[2].Labels = append(r.fake.Issues[2].Labels, fakegithub.Label{Name: keepLabel})
	r.fake.Releases[0].Assets = append(r.fake.Releases[0].Assets,
		&fakegithub.Asset{ID: 999, Name: "put here by hand.zip", State: "uploaded", Created: r.clock})

	r.clock = r.clock.Add(89 * 24 * time.Hour)
	r.pass()
	if len(r.files()) != 5 {
		t.Fatalf("too soon: %v", r.files())
	}
	r.clock = r.clock.Add(48 * time.Hour)
	r.fake.Fail = func(method, path string) (int, bool) {
		if strings.HasSuffix(path, "/issues") {
			return 500, false
		}
		return 0, false
	}
	r.pass()
	if len(r.files()) != 5 {
		t.Fatalf("deleted without knowing what to keep: %v", r.files())
	}
	r.fake.Fail = nil
	r.pass()
	got := strings.Join(r.files(), " ")
	if strings.Contains(got, plainBug) || !strings.Contains(got, keptBug) || !strings.Contains(got, inComment) || !strings.Contains(got, "by hand") {
		t.Errorf("left: %v (the plain one is %s)", got, plainBug)
	}
}

func TestStatsAndOtherPaths(t *testing.T) {
	r := newRig(t)
	r.take(packed(t, bug("x")))
	r.post([]byte("x"), "203.0.113.5")
	get := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.service.Handler().ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	var s stats
	if err := json.Unmarshal(get("GET", "/stats").Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	if s.Accepted != 1 || s.Waiting != 1 || s.WaitingBytes == 0 || s.Refused["malformed"] != 1 {
		t.Errorf("%+v", s)
	}
	if c := get("GET", "/reports").Code; c != http.StatusMethodNotAllowed {
		t.Error("GET /reports:", c)
	}
	if c := get("GET", "/").Code; c != http.StatusNotFound {
		t.Error("GET /:", c)
	}
}

func TestTokenGoesOnlyToGitHub(t *testing.T) {
	if _, err := NewGitHub("http://example.com", repo, "1", appKey()); err == nil {
		t.Error("took plain http")
	}
	g, err := NewGitHub("https://api.github.com", repo, "1", appKey())
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"https://example.com/x{?name}", "http://uploads.github.com/x", "::"} {
		if _, err := g.upload(context.Background(), &release{UploadURL: address}, "x", nil); err == nil || !strings.Contains(err.Error(), "isn't GitHub's") {
			t.Errorf("%s: %v", address, err)
		}
	}
}

// many at once, with Run passing them on meanwhile
func TestAtOnce(t *testing.T) {
	r := newRig(t)
	r.service.now, r.service.github.now = time.Now, time.Now
	r.service.log = func(string) {}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.service.Run(ctx); close(done) }()
	server := httptest.NewServer(r.service.Handler())
	defer server.Close()
	var all sync.WaitGroup
	for i := range 20 {
		data := packed(t, bug(fmt.Sprint("report ", i)))
		all.Add(1)
		go func() {
			defer all.Done()
			resp, err := http.Post(server.URL+"/reports", "application/zip", bytes.NewReader(data))
			if err != nil || resp.StatusCode != 202 {
				t.Error(err, resp)
				return
			}
			resp.Body.Close()
		}()
	}
	all.Wait()
	for range 200 {
		if r.service.Waiting() == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	stop()
	<-done
	r.waiting(0)
	if len(r.fake.Issues) != 20 {
		t.Errorf("%d issues", len(r.fake.Issues))
	}
}
