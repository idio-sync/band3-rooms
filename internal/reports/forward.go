package reports

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// repeats of a crash that get a comment; the rest only raise its count
	maxComments = 10
	keepFiles   = 90 * 24 * time.Hour
	keepLabel   = "keep-files"
	filesTag    = "files-"
)

var errMonth = errors.New("this month's traffic is used up")

// pass tries every report that's due, then the day's other work, and says how
// long until there may be more to do.
func (s *Service) pass(ctx context.Context) time.Duration {
	if s.rebuild {
		if err := s.readIssues(ctx); err != nil {
			s.log("reading the issues back: " + err.Error())
			return 5 * time.Minute
		}
		s.rebuild = false
	}
	for _, r := range s.queue.list() {
		if ctx.Err() != nil {
			return 0
		}
		if s.now().Before(r.Next) {
			continue
		}
		err := s.send(ctx, r)
		if err == nil {
			err = s.queue.done(r, s.now())
		}
		if err == nil {
			s.log("report " + r.Number + " passed on")
			continue
		}
		if ctx.Err() != nil {
			return 0
		}
		r.Tries++
		r.Next = s.now().Add(s.delay(r.Tries, err))
		s.log(fmt.Sprintf("report %s waits until %s: %v", r.Number, r.Next.UTC().Format(time.DateTime), err))
		if err := s.queue.save(r); err != nil {
			s.log(err.Error())
		}
	}
	s.watch(ctx)
	s.sweepDaily(ctx)

	wait := time.Hour
	for _, r := range s.queue.list() {
		wait = min(wait, max(time.Second, r.Next.Sub(s.now())))
	}
	return wait
}

func (s *Service) delay(tries int, err error) time.Duration {
	if errors.Is(err, errMonth) {
		now := s.now().UTC()
		return time.Date(now.Year(), now.Month()+1, 1, 0, 1, 0, 0, time.UTC).Sub(now)
	}
	d := 6 * time.Hour
	if tries < 9 {
		d = min(d, time.Minute<<(tries-1))
	}
	var e *apiError
	if errors.As(err, &e) {
		d = max(d, e.Wait)
	}
	return d
}

// send does whatever of a report's way to GitHub isn't done yet.
func (s *Service) send(ctx context.Context, r *record) error {
	data, err := os.ReadFile(s.queue.zipPath(r.Number))
	if err != nil {
		return err
	}
	report, err := Parse(data)
	if err != nil {
		return err
	}
	if report.Signature != "" {
		known := 0
		s.queue.look(func(st *state) { known = st.Signatures[report.Signature] })
		if known != 0 {
			gone, err := s.repeat(ctx, r, report, data, known)
			if err != nil || !gone {
				return err
			}
			if err := s.queue.change(func(st *state) { delete(st.Signatures, report.Signature) }); err != nil {
				return err
			}
		}
	}
	return s.fresh(ctx, r, report, data)
}

// fresh opens an issue for a report.
func (s *Service) fresh(ctx context.Context, r *record, report *Report, data []byte) error {
	if err := s.upload(ctx, r, data); err != nil {
		return err
	}
	number := 0
	if r.Asked {
		// asked for before, without an answer: it may be there
		seen := 0
		err := s.github.issues(ctx, "", func(i *issue) bool {
			if m, ok := readMarker(i.Body); ok && m.Number == r.Number {
				number = i.Number
			}
			seen++
			return number == 0 && seen < 500
		})
		if err != nil {
			return err
		}
	}
	if number == 0 {
		if err := s.ask(r); err != nil {
			return err
		}
		var err error
		number, err = s.github.createIssue(ctx, title(report), issueBody(report, r.Number, r.File), labels(report))
		if err != nil {
			return err
		}
	}
	if report.Signature == "" {
		return nil
	}
	return s.queue.change(func(st *state) { st.Signatures[report.Signature] = number })
}

// repeat adds a report to its crash's issue. gone is true when that issue no
// longer exists.
func (s *Service) repeat(ctx context.Context, r *record, report *Report, data []byte, number int) (gone bool, err error) {
	i, err := s.github.getIssue(ctx, number)
	if st := statusOf(err); st == http.StatusNotFound || st == http.StatusGone || st == http.StatusMovedPermanently {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	m, ok := readMarker(i.Body)
	if !ok {
		// edited away: counted anew from the comments there are
		m = marker{Signature: report.Signature, Count: 1, Comments: i.Comments}
	}
	if m.Last == r.Number || m.Number == r.Number {
		return false, nil // done, but for forgetting it
	}
	regressed := false
	if i.State == "closed" && i.StateReason == "completed" && i.ClosedAt != nil {
		// a nightly from a later day than the fix has it
		built, ok := report.BuildDate()
		closed := i.ClosedAt.UTC().Truncate(24 * time.Hour)
		regressed = ok && built.After(closed)
	}
	if regressed || (i.State == "open" && m.Comments < maxComments) {
		if err := s.upload(ctx, r, data); err != nil {
			return false, err
		}
		if err := s.comment(ctx, r, report, number); err != nil {
			return false, err
		}
		m.Comments++
	}
	m.Count++
	m.Last = r.Number
	change := map[string]any{"body": recount(i.Body, m, report.Build)}
	if regressed {
		names := []string{"regressed"}
		for _, l := range i.Labels {
			if l.Name != "regressed" {
				names = append(names, l.Name)
			}
		}
		change["state"], change["labels"] = "open", names
	}
	return false, s.github.updateIssue(ctx, number, change)
}

func (s *Service) comment(ctx context.Context, r *record, report *Report, number int) error {
	if r.Asked {
		there, err := s.github.comments(ctx, number, r.Received.Add(-time.Hour))
		if err != nil {
			return err
		}
		if slices.ContainsFunc(there, func(body string) bool { m, ok := readMarker(body); return ok && m.Number == r.Number }) {
			return nil
		}
	}
	if err := s.ask(r); err != nil {
		return err
	}
	return s.github.comment(ctx, number, marker{Number: r.Number}.String()+"\n\n"+details(report, r.Number, r.File))
}

// ask notes that GitHub is about to be asked for something it must not make twice.
func (s *Service) ask(r *record) error {
	r.Asked = true
	return s.queue.save(r)
}

// upload puts a report's zip on its month's release, within the month's limit.
func (s *Service) upload(ctx context.Context, r *record, data []byte) error {
	if r.File != "" {
		return nil
	}
	month := s.now().UTC().Format("2006-01")
	over := false
	s.queue.look(func(st *state) {
		sent := st.Sent
		if st.Month != month {
			sent = 0
		}
		over = sent+r.Size > s.limits.MonthBytes
	})
	if over {
		return errMonth
	}
	rel, err := s.github.release(ctx, filesTag+month)
	if err != nil {
		return err
	}
	a, err := s.github.upload(ctx, rel, r.Number+".zip", data)
	if err != nil {
		return err
	}
	r.File = a.URL
	if err := s.queue.save(r); err != nil {
		return err
	}
	return s.queue.change(func(st *state) {
		if st.Month != month {
			st.Month, st.Sent = month, 0
		}
		st.Sent += r.Size
	})
}

// readIssues finds each crash's issue again, for a service that lost its state.
func (s *Service) readIssues(ctx context.Context) error {
	found := map[string]int{}
	err := s.github.issues(ctx, "&labels=crash", func(i *issue) bool {
		if m, ok := readMarker(i.Body); ok && m.Signature != "" {
			// the newest of them, unless an older one is the open one
			if found[m.Signature] == 0 || i.State == "open" {
				found[m.Signature] = i.Number
			}
		}
		return true
	})
	if err != nil {
		return err
	}
	return s.queue.change(func(st *state) {
		for sig, n := range found {
			if st.Signatures[sig] == 0 {
				st.Signatures[sig] = n
			}
		}
	})
}

// watch opens an issue, once, when reports have waited a day.
func (s *Service) watch(ctx context.Context) {
	list := s.queue.list()
	alerted := false
	s.queue.look(func(st *state) { alerted = st.Alerted })
	late := len(list) > 0 && s.now().Sub(list[0].Received) > 24*time.Hour
	if late == alerted {
		return
	}
	if late {
		text := fmt.Sprintf("%d reports haven't been passed on, the oldest since %s UTC. The relay's log on the VM says why: "+
			"`journalctl -u band3-reports`.", len(list), list[0].Received.UTC().Format(time.DateTime))
		if _, err := s.github.createIssue(ctx, "Reports are waiting on the VM", text, []string{"new", "relay"}); err != nil {
			s.log(fmt.Sprintf("%d reports have waited over a day, and GitHub can't be told: %v", len(list), err))
			return
		}
	}
	if err := s.queue.change(func(st *state) { st.Alerted = late }); err != nil {
		s.log(err.Error())
	}
}

func (s *Service) sweepDaily(ctx context.Context) {
	due := false
	s.queue.look(func(st *state) { due = s.now().Sub(st.Swept) > 24*time.Hour })
	if !due {
		return
	}
	n, err := s.sweep(ctx)
	if n > 0 {
		s.log(fmt.Sprintf("deleted %d old zips", n))
	}
	if err != nil {
		s.log("deleting old zips: " + err.Error())
		return // tried again in an hour at most
	}
	if err := s.queue.change(func(st *state) { st.Swept = s.now() }); err != nil {
		s.log(err.Error())
	}
}

var zipName = regexp.MustCompile(`^([A-HJ-NP-Z2-9]{6})\.zip$`)

// sweep deletes the zips older than 90 days, but for those of issues labelled
// keep-files. Without a full list of those, nothing is deleted.
func (s *Service) sweep(ctx context.Context) (int, error) {
	releases, err := s.github.releases(ctx)
	if err != nil {
		return 0, err
	}
	old := map[int64]string{}
	for _, rel := range releases {
		if !strings.HasPrefix(rel.Tag, filesTag) {
			continue
		}
		assets, err := s.github.assets(ctx, rel.ID)
		if err != nil {
			return 0, err
		}
		for _, a := range assets {
			// only what was put there by this
			if m := zipName.FindStringSubmatch(a.Name); m != nil && s.now().Sub(a.Created) > keepFiles {
				old[a.ID] = m[1]
			}
		}
	}
	if len(old) == 0 {
		return 0, nil
	}
	keep := map[string]bool{}
	var kept []int
	err = s.github.issues(ctx, "&labels="+keepLabel, func(i *issue) bool {
		if m, ok := readMarker(i.Body); ok {
			keep[m.Number] = true
		}
		kept = append(kept, i.Number)
		return true
	})
	if err != nil {
		return 0, err
	}
	for _, n := range kept {
		bodies, err := s.github.comments(ctx, n, time.Time{})
		if err != nil {
			return 0, err
		}
		for _, body := range bodies {
			if m, ok := readMarker(body); ok {
				keep[m.Number] = true
			}
		}
	}
	n := 0
	for id, number := range old {
		if keep[number] {
			continue
		}
		if err := s.github.deleteAsset(ctx, id); err != nil && statusOf(err) != http.StatusNotFound {
			return n, err
		}
		n++
	}
	return n, nil
}
