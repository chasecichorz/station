package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Rule is one line of the schedule file.
//
//	hourly :00 cart f1
//	daily 08:00 load /home/me/morning.m3u8
//	mon,wed,fri 17:30 queue /home/me/promo.mp3
//	sat 06:00 automation on
type Rule struct {
	Hourly bool
	Days   map[time.Weekday]bool // nil means every day
	Hour   int
	Minute int
	Action string
	Arg    string
	Line   string // The line as written, to recognise the rule after an edit.

	// lastDue is the time this rule last came due and was dealt with.
	lastDue time.Time
}

var ruleRe = regexp.MustCompile(`^(\S+)\s+(\S+)\s+(\S+)\s*(.*)$`)

var dayNames = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
	"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

func parseRule(line string) (*Rule, error) {
	m := ruleRe.FindStringSubmatch(line)
	if m == nil {
		return nil, fmt.Errorf("expected when, time, action")
	}
	r := &Rule{Action: strings.ToLower(m[3]), Arg: strings.TrimSpace(m[4]), Line: line}
	when := strings.ToLower(m[1])
	switch when {
	case "hourly":
		r.Hourly = true
	case "daily":
	default:
		r.Days = map[time.Weekday]bool{}
		for _, d := range strings.Split(when, ",") {
			wd, ok := dayNames[d]
			if !ok {
				return nil, fmt.Errorf("unknown day %q", d)
			}
			r.Days[wd] = true
		}
	}
	h, min, ok := strings.Cut(m[2], ":")
	if !ok {
		return nil, fmt.Errorf("time must look like 08:00 or :30")
	}
	var err error
	if r.Minute, err = strconv.Atoi(min); err != nil || r.Minute < 0 || r.Minute > 59 {
		return nil, fmt.Errorf("bad minute in %q", m[2])
	}
	if r.Hourly {
		if h != "" {
			return nil, fmt.Errorf("hourly rules take only minutes, like :30")
		}
	} else if r.Hour, err = strconv.Atoi(h); err != nil || r.Hour < 0 || r.Hour > 23 {
		return nil, fmt.Errorf("bad hour in %q", m[2])
	}
	switch r.Action {
	case "cart":
		if _, ok := cartIndex(strings.ToLower(r.Arg)); !ok {
			return nil, fmt.Errorf("cart must be f1 to f24")
		}
		r.Arg = strings.ToLower(r.Arg)
	case "load", "queue":
		if r.Arg == "" {
			return nil, fmt.Errorf("%s needs a file path", r.Action)
		}
	case "automation":
		r.Arg = strings.ToLower(r.Arg)
		if r.Arg != "on" && r.Arg != "off" {
			return nil, fmt.Errorf("automation must be on or off")
		}
	default:
		return nil, fmt.Errorf("unknown action %q", r.Action)
	}
	return r, nil
}

func parseSchedule(text string) ([]*Rule, []string) {
	var rules []*Rule
	var errs []string
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		r, err := parseRule(line)
		if err != nil {
			errs = append(errs, fmt.Sprintf("line %d: %v", i+1, err))
			continue
		}
		rules = append(rules, r)
	}
	return rules, errs
}

func (r *Rule) Matches(t time.Time) bool {
	if t.Minute() != r.Minute {
		return false
	}
	if r.Hourly {
		return true
	}
	if t.Hour() != r.Hour {
		return false
	}
	return r.Days == nil || r.Days[t.Weekday()]
}

// LastDue finds the latest moment, later than after and no later than upto,
// at which this rule comes due. Looking at the whole stretch since the last
// check, not only at the current minute, is what stops a rule being skipped
// when the clock is put forward or the program was busy.
//
// On the night summer time starts, a time that does not exist (02:30) comes
// due at the moment the clock would have shown it (03:30). On the night it
// ends, a time that happens twice (01:30) comes due once.
func (r *Rule) LastDue(after, upto time.Time) (time.Time, bool) {
	if !upto.After(after) {
		return time.Time{}, false
	}
	if r.Hourly {
		// Nothing older than a day matters, and it bounds the search.
		if floor := upto.Add(-25 * time.Hour); after.Before(floor) {
			after = floor
		}
		for t := upto.Truncate(time.Minute); t.After(after); t = t.Add(-time.Minute) {
			if t.Minute() == r.Minute {
				return t, true
			}
		}
		return time.Time{}, false
	}
	y, m, d := upto.Date()
	for back := 0; back <= 8; back++ {
		c := time.Date(y, m, d-back, r.Hour, r.Minute, 0, 0, upto.Location())
		if !c.After(after) {
			return time.Time{}, false
		}
		if c.After(upto) {
			continue
		}
		// The day of the week is that of the calendar day asked for, even
		// if the clock change moved the moment itself.
		day := time.Date(y, m, d-back, 12, 0, 0, 0, upto.Location()).Weekday()
		if r.Days == nil || r.Days[day] {
			return c, true
		}
	}
	return time.Time{}, false
}

func cartIndex(k string) (int, bool) {
	if !strings.HasPrefix(k, "f") {
		return 0, false
	}
	n, err := strconv.Atoi(k[1:])
	if err != nil || n < 1 || n > 24 {
		return 0, false
	}
	return n, true
}
