package reports

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// marker is an HTML comment on the first line of every issue and comment made
// here, by which one already made is found again and a crash's repeats are
// counted. It's only read from the first line, which nothing a player wrote is
// ever on.
type marker struct {
	Number    string `json:"number"`
	Signature string `json:"signature,omitempty"`
	// reports of this crash, how many have a comment, and the last one counted
	Count    int    `json:"count,omitempty"`
	Comments int    `json:"comments,omitempty"`
	Last     string `json:"last,omitempty"`
}

const markerStart, markerEnd = "<!-- band3-report ", " -->"

func (m marker) String() string {
	data, _ := json.Marshal(m) // escapes < and >, so it can't end the comment
	return markerStart + string(data) + markerEnd
}

func readMarker(body string) (marker, bool) {
	line, _, _ := strings.Cut(body, "\n")
	line = strings.TrimSuffix(line, "\r")
	if !strings.HasPrefix(line, markerStart) || !strings.HasSuffix(line, markerEnd) {
		return marker{}, false
	}
	var m marker
	err := json.Unmarshal([]byte(line[len(markerStart):len(line)-len(markerEnd)]), &m)
	return m, err == nil
}

// block is text in a code block, where GitHub makes nothing of it: no mentions,
// links or pictures. Its fence is longer than any run of backticks in the text,
// so the text can't end it.
func block(text string) string {
	text = strings.Trim(plain(text), "\n")
	longest, run := 0, 0
	for _, r := range text {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "text\n" + text + "\n" + fence
}

// cell is a short text as code in a table.
func cell(text string) string {
	text = strings.Map(func(r rune) rune {
		switch r {
		case '`', '|', '\\', '\n', '\t':
			return ' '
		}
		return r
	}, plain(text))
	if text = strings.TrimSpace(text); text == "" {
		return "unknown"
	}
	return "`" + cut(text, 120) + "`"
}

func cut(text string, runes int) string {
	if utf8.RuneCountInString(text) <= runes {
		return text
	}
	return string([]rune(text)[:runes-1]) + "…"
}

// kindName is "access violation" for "access-violation".
func kindName(kind string) string { return strings.ReplaceAll(kind, "-", " ") }

func title(r *Report) string {
	if r.IsCrash() {
		t := "Crash: " + kindName(r.Crash)
		if parts := strings.Split(r.Signature, ":"); len(parts) > 1 {
			// one of the game's functions, or an F and a hash for one of band3's
			if strings.HasPrefix(parts[1], "F") {
				t += " in band3 (" + parts[1] + ")"
			} else {
				t += " at " + parts[1]
			}
		}
		return t
	}
	for _, line := range strings.Split(plain(r.What), "\n") {
		if line = strings.Join(strings.Fields(line), " "); line != "" {
			return "Bug: " + cut(line, 80)
		}
	}
	return "Bug report"
}

// labels a new issue starts with. "new" is taken off by hand once it's read.
func labels(r *Report) []string {
	l := []string{"new", "bug"}
	if r.IsCrash() {
		l[1] = "crash"
	}
	switch strings.ToLower(r.OS) {
	case "windows":
		l = append(l, "windows")
	case "linux":
		l = append(l, "linux")
	case "mac", "macos":
		l = append(l, "mac")
	}
	return l
}

var frameLine = regexp.MustCompile(`^\s+#\d+ `)

// frames is what ended the run and the functions it was in: the last trace in
// the crash report, as a run that went on may have left others before it.
func frames(crash string) string {
	const most = 32
	var out []string
	count := 0
	for _, line := range strings.Split(plain(crash), "\n") {
		switch {
		case strings.HasPrefix(line, "[crash-trace]"):
			out, count = []string{cut(line, 300)}, 0
		case frameLine.MatchString(line):
			if count++; count <= most {
				out = append(out, cut(line, 200))
			}
		}
	}
	return strings.Join(out, "\n")
}

// details is an issue's or a comment's text, under its marker. file is a link
// to its zip.
func details(r *Report, number, file string) string {
	var b strings.Builder
	b.WriteString("**What happened**\n\n" + block(r.What) + "\n\n")
	if strings.TrimSpace(r.Contact) != "" {
		b.WriteString("**Contact**\n\n" + block(r.Contact) + "\n\n")
	}
	b.WriteString("| | |\n|---|---|\n")
	for _, row := range [][2]string{
		{"Report", number}, {"Build", r.Build}, {"OS", r.OS}, {"Renderer", r.Renderer},
		{"GPU", r.GPU}, {"Reported from", r.From}, {"Run", r.Run},
	} {
		fmt.Fprintf(&b, "| %s | %s |\n", row[0], cell(row[1]))
	}
	fmt.Fprintf(&b, "| Files | [%s.zip](%s) |\n", number, file)
	if f := frames(r.CrashText); f != "" {
		b.WriteString("\n**Crash**\n\n" + block(f) + "\n")
	}
	return b.String()
}

func countLine(m marker, build string) string {
	if m.Count == 1 {
		return "Seen once."
	}
	return fmt.Sprintf("**Seen %d times**, last on %s.", m.Count, cell(build))
}

// issueBody is a new issue's text. A crash with a signature says how often it
// was seen on its second line.
func issueBody(r *Report, number, file string) string {
	m := marker{Number: number}
	if r.Signature == "" {
		return m.String() + "\n\n" + details(r, number, file)
	}
	m.Signature, m.Count, m.Last = r.Signature, 1, number
	return m.String() + "\n" + countLine(m, r.Build) + "\n\n" + details(r, number, file)
}

// recount is an issue's text with its marker and count replaced, the rest as it
// was: it may have been edited by hand.
func recount(body string, m marker, build string) string {
	if _, ok := readMarker(body); ok {
		_, body, _ = strings.Cut(body, "\n")
		if line, rest, _ := strings.Cut(body, "\n"); strings.HasPrefix(line, "Seen once") || strings.HasPrefix(line, "**Seen ") {
			body = rest
		}
	}
	return m.String() + "\n" + countLine(m, build) + "\n\n" + strings.TrimLeft(body, "\r\n")
}
