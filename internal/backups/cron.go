package backups

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

type cronField struct {
	values   uint64
	wildcard bool
}

func (f cronField) has(n int) bool { return f.values&(uint64(1)<<n) != 0 }

type cronSchedule struct {
	minute, hour, day, month, weekday cronField
}

func parseMachineCron(expression string) (cronSchedule, error) {
	var result cronSchedule
	fields := strings.Fields(expression)
	if len(fields) != 5 || len(expression) > 192 {
		return result, fmt.Errorf("%w: backup cron requires five fields in UTC", registry.ErrInvalid)
	}
	var err error
	result.minute, err = parseCronField(fields[0], 0, 59, "")
	if err != nil {
		return result, err
	}
	result.hour, err = parseCronField(fields[1], 0, 23, "")
	if err != nil {
		return result, err
	}
	result.day, err = parseCronField(fields[2], 1, 31, "")
	if err != nil {
		return result, err
	}
	result.month, err = parseCronField(fields[3], 1, 12, "JAN FEB MAR APR MAY JUN JUL AUG SEP OCT NOV DEC")
	if err != nil {
		return result, err
	}
	result.weekday, err = parseCronField(fields[4], 0, 7, "SUN MON TUE WED THU FRI SAT")
	if result.weekday.has(7) {
		result.weekday.values |= 1
	}
	return result, err
}

func parseCronField(field string, min, max int, names string) (cronField, error) {
	result := cronField{}
	invalid := fmt.Errorf("%w: invalid backup cron field %q", registry.ErrInvalid, field)
	nameList := strings.Fields(names)
	value := func(s string) (int, error) {
		for i, name := range nameList {
			if strings.EqualFold(s, name) {
				return min + i, nil
			}
		}
		n, err := strconv.Atoi(s)
		if err != nil || n < min || n > max || strings.HasPrefix(s, "+") {
			return 0, invalid
		}
		return n, nil
	}
	for item := range strings.SplitSeq(field, ",") {
		span, rawStep, stepped := strings.Cut(item, "/")
		step := 1
		if stepped {
			var err error
			step, err = strconv.Atoi(rawStep)
			if err != nil || step < 1 || step > max-min+1 || strings.HasPrefix(rawStep, "+") {
				return result, invalid
			}
		}
		first, last := min, max
		if span == "*" {
			result.wildcard = true
		} else {
			left, right, ranged := strings.Cut(span, "-")
			var err error
			first, err = value(left)
			if err != nil {
				return result, err
			}
			if ranged {
				last, err = value(right)
				if err != nil || last < first {
					return result, invalid
				}
			} else if !stepped {
				last = first
			}
		}
		for i := first; i <= last; i += step {
			result.values |= uint64(1) << i
		}
	}
	return result, nil
}

func (s cronSchedule) next(after time.Time) time.Time {
	first := after.UTC().Truncate(time.Minute).Add(time.Minute)
	day := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
	for end := day.AddDate(8, 0, 1); day.Before(end); day = day.AddDate(0, 0, 1) {
		if !s.month.has(int(day.Month())) {
			continue
		}
		date, weekday := s.day.has(day.Day()), s.weekday.has(int(day.Weekday()))
		matches := date || weekday
		if s.day.wildcard || s.weekday.wildcard {
			matches = date && weekday
		}
		if !matches {
			continue
		}
		for hour := 0; hour < 24; hour++ {
			if !s.hour.has(hour) {
				continue
			}
			for minute := 0; minute < 60; minute++ {
				if !s.minute.has(minute) {
					continue
				}
				at := day.Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
				if !at.Before(first) {
					return at
				}
			}
		}
	}
	return time.Time{}
}
