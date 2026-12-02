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
}

var ruleRe = regexp.MustCompile(`^(\S+)\s+(\S+)\s+(\S+)\s*(.*)$`)

var dayNames = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday,
	"wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

func parseRule(line string) (*Rule, error) {
	m := ruleRe.FindStringSubmatch(line)
	if m == nil {
		return nil, fmt.Errorf("expected when, time, action")
	}
	r := &Rule{Action: strings.ToLower(m[3]), Arg: strings.TrimSpace(m[4])}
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
