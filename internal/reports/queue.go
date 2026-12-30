package reports

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// record is what's known of a waiting report besides its zip: enough to go on
// from where a restart left it without doing anything twice.
type record struct {
	Number   string    `json:"number"`
	ID       string    `json:"id"`
	Received time.Time `json:"received"`
	Size     int64     `json:"size"`
	// its zip's address on GitHub, once it's there
	File string `json:"file,omitempty"`
	// an issue or a comment was asked for, and may exist though no answer came
	Asked bool      `json:"asked,omitempty"`
	Tries int       `json:"tries,omitempty"`
	Next  time.Time `json:"next,omitzero"`
}

type sentReport struct {
	Number string    `json:"number"`
	At     time.Time `json:"at"`
}

// state is what outlives the reports: state.json.
type state struct {
	// what was sent to GitHub this month, for the monthly limit
	Month string `json:"month"`
	Sent  int64  `json:"sent"`
	// crashes' issues, by signature
	Signatures map[string]int `json:"signatures"`
	// reports passed on lately, by ID, so one sent again gets its number
	Recent   map[string]sentReport `json:"recent"`
	Accepted int64                 `json:"accepted"`
	Swept    time.Time             `json:"swept"`
	// the "reports are waiting" issue was opened for this wait
	Alerted bool `json:"alerted"`
}

// queue is the reports waiting, in a folder: <number>.zip and <number>.json for
// each, and state.json beside the folder. Safe from any goroutine.
type queue struct {
	dir, statePath string

	mu      sync.Mutex
	waiting map[string]*record
	bytes   int64
	state   state
}

var numberPattern = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{6}$`)

// openQueue reads what a run before left. fresh is true without a state.json
// (or with a broken one, which is set aside): the issues then say what it did.
func openQueue(root string) (q *queue, fresh bool, err error) {
	q = &queue{dir: filepath.Join(root, "queue"), statePath: filepath.Join(root, "state.json"), waiting: map[string]*record{}}
	if err := os.MkdirAll(q.dir, 0o700); err != nil {
		return nil, false, err
	}
	data, err := os.ReadFile(q.statePath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fresh = true
	case err != nil:
		return nil, false, err
	default:
		if json.Unmarshal(data, &q.state) != nil {
			q.state, fresh = state{}, true
			if err := os.Rename(q.statePath, q.statePath+".broken"); err != nil {
				return nil, false, err
			}
		}
	}
	if q.state.Signatures == nil {
		q.state.Signatures = map[string]int{}
	}
	if q.state.Recent == nil {
		q.state.Recent = map[string]sentReport{}
	}
	entries, err := os.ReadDir(q.dir)
	if err != nil {
		return nil, false, err
	}
	for _, e := range entries {
		number, isRecord := strings.CutSuffix(e.Name(), ".json")
		if !isRecord || !numberPattern.MatchString(number) {
			continue
		}
		var r record
		data, err := os.ReadFile(filepath.Join(q.dir, e.Name()))
		if err != nil || json.Unmarshal(data, &r) != nil || r.Number != number {
			continue
		}
		if _, err := os.Stat(q.zipPath(number)); err != nil {
			continue
		}
		q.waiting[number] = &r
		q.bytes += r.Size
	}
	// what a stop in the middle of adding or removing one left: the record is
	// written last and removed first, so a zip without one is no report
	for _, e := range entries {
		number, _, _ := strings.Cut(e.Name(), ".")
		if q.waiting[number] == nil || strings.HasSuffix(e.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(q.dir, e.Name()))
		}
	}
	return q, fresh, q.saveState()
}

func (q *queue) zipPath(number string) string    { return filepath.Join(q.dir, number+".zip") }
func (q *queue) recordPath(number string) string { return filepath.Join(q.dir, number+".json") }

// numberOf is the number a report with this ID already has.
func (q *queue) numberOf(id string) (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.numberLocked(id)
}

func (q *queue) numberLocked(id string) (string, bool) {
	if s, ok := q.state.Recent[id]; ok {
		return s.Number, true
	}
	for _, r := range q.waiting {
		if r.ID == id {
			return r.Number, true
		}
	}
	return "", false
}

var errFull = errors.New("the queue is full")

// add keeps a report, on the disk by the time it returns its number.
func (q *queue) add(id string, data []byte, now time.Time, limit int64, newNumber func() string) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if number, ok := q.numberLocked(id); ok {
		return number, nil
	}
	size := int64(len(data))
	if q.bytes+size > limit {
		return "", errFull
	}
	number := newNumber()
	for q.waiting[number] != nil {
		number = newNumber()
	}
	r := &record{Number: number, ID: id, Received: now, Size: size}
	if err := writeFile(q.zipPath(number), data); err != nil {
		return "", err
	}
	if err := q.save(r); err != nil {
		_ = os.Remove(q.zipPath(number))
		return "", err
	}
	q.waiting[number] = r
	q.bytes += size
	q.state.Accepted++
	return number, nil
}

// save writes a report's record. Only add and the forwarder call it, for
// different reports.
func (q *queue) save(r *record) error {
	data, _ := json.Marshal(r)
	return writeFile(q.recordPath(r.Number), data)
}

// done forgets a report GitHub has, but for its number.
func (q *queue) done(r *record, now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id, s := range q.state.Recent {
		if now.Sub(s.At) > 7*24*time.Hour {
			delete(q.state.Recent, id)
		}
	}
	q.state.Recent[r.ID] = sentReport{Number: r.Number, At: now}
	if err := q.saveState(); err != nil {
		return err
	}
	if err := os.Remove(q.recordPath(r.Number)); err != nil {
		return err
	}
	_ = os.Remove(q.zipPath(r.Number))
	delete(q.waiting, r.Number)
	q.bytes -= r.Size
	return nil
}

// change edits the state and writes it.
func (q *queue) change(f func(*state)) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	f(&q.state)
	return q.saveState()
}

func (q *queue) look(f func(*state)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	f(&q.state)
}

func (q *queue) saveState() error {
	data, _ := json.MarshalIndent(q.state, "", " ")
	return writeFile(q.statePath, data)
}

// list is the waiting reports, the first received first.
func (q *queue) list() []*record {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]*record, 0, len(q.waiting))
	for _, r := range q.waiting {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Received.Before(out[j].Received) })
	return out
}

func (q *queue) size() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.bytes
}

// writeFile replaces a file with all of data or not at all, and has it on the
// disk before it returns.
func writeFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("writing %s: %w", filepath.Base(path), err)
	}
	// the rename too; a system that can't sync a folder says so, harmlessly
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}
