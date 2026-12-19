package ctl

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Schedules as people write and read them: days of the week in words for
// "capi admin update --auto HH:MM --days ...", and a cron line said in plain words.

var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

var dayWords = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

// dayNumber reads one day: a name (mon, monday) or its cron number (0-7, 0
// and 7 are Sunday).
func dayNumber(s string) (int, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	for i, n := range dayNames {
		if s == n || s == strings.ToLower(dayWords[i]) {
			return i, nil
		}
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 0 && n <= 7 {
		return n % 7, nil
	}
	return 0, fmt.Errorf("%q is not a day of the week (mon, tue, wed, thu, fri, sat, sun)", s)
}

// cronDays turns days written as mon-fri, mon,wed,fri or sat into the
// weekday field of a cron line: "*" for every day, "1-5" for Monday to
// Friday, otherwise the numbers in order.
func cronDays(spec string) (string, error) {
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "", "daily", "everyday", "every-day", "all":
		return "*", nil
	case "weekdays":
		return "1-5", nil
	case "weekends", "weekend":
		return "0,6", nil
	}
	var days []int
	for _, part := range strings.Split(spec, ",") {
		from, to, isRange := strings.Cut(part, "-")
		a, err := dayNumber(from)
		if err != nil {
			return "", err
		}
		b := a
		if isRange {
			if b, err = dayNumber(to); err != nil {
				return "", err
			}
		}
		// a range may wrap past Saturday: fri-mon is Friday to Monday
		for d := a; ; d = (d + 1) % 7 {
			if !slices.Contains(days, d) {
				days = append(days, d)
			}
			if d == b {
				break
			}
		}
	}
	slices.Sort(days)
	switch {
	case len(days) == 7:
		return "*", nil
	case slices.Equal(days, []int{1, 2, 3, 4, 5}):
		return "1-5", nil
	}
	out := make([]string, len(days))
	for i, d := range days {
		out[i] = strconv.Itoa(d)
	}
	return strings.Join(out, ","), nil
}

// sayList joins words as "a, b and c".
func sayList(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// sayDays reads a weekday field of plain numbers, lists and ranges; ok is
// false for anything else (steps, names).
func sayDays(field string) (words []string, ok bool) {
	for _, part := range strings.Split(field, ",") {
		from, to, isRange := strings.Cut(part, "-")
		a, errA := strconv.Atoi(from)
		b := a
		var errB error
		if isRange {
			b, errB = strconv.Atoi(to)
		}
		if errA != nil || errB != nil || a < 0 || a > 7 || b < 0 || b > 7 || b < a {
			return nil, false
		}
		for d := a; d <= b; d++ {
			if w := dayWords[d%7]; !slices.Contains(words, w) {
				words = append(words, w)
			}
		}
	}
	return words, true
}

// describeSchedule says a cron line in plain words, for example "every
// Monday at 04:00"; a line it does not know how to say is shown as it is.
func describeSchedule(line string) string {
	f := strings.Fields(line)
	if len(f) != 5 {
		return fmt.Sprintf("on the cron schedule %q", line)
	}
	m, errM := strconv.Atoi(f[0])
	h, errH := strconv.Atoi(f[1])
	if errM != nil || errH != nil || m < 0 || m > 59 || h < 0 || h > 23 || f[3] != "*" {
		return fmt.Sprintf("on the cron schedule %q", line)
	}
	at := fmt.Sprintf("%02d:%02d", h, m)
	dom, dow := f[2], f[4]
	switch {
	case dom == "*" && dow == "*":
		return "every day at " + at
	case dom == "*" && dow == "1-5":
		return "on weekdays (Monday to Friday) at " + at
	case dom == "*":
		if words, ok := sayDays(dow); ok {
			if len(words) == 7 {
				return "every day at " + at
			}
			return "every " + sayList(words) + " at " + at
		}
	case dow == "*":
		if d, err := strconv.Atoi(dom); err == nil && d >= 1 && d <= 31 {
			return fmt.Sprintf("on day %d of every month at %s", d, at)
		}
	}
	return fmt.Sprintf("on the cron schedule %q", line)
}

// sayWhen writes a time from the server (RFC 3339) in the server's own
// local time, as "Mon 22 Dec 04:00"; anything else is returned as it is.
func sayWhen(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Format("Mon 2 Jan 15:04")
}
