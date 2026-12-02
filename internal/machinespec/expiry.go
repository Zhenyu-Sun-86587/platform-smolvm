package machinespec

import (
	"strconv"
	"strings"
	"time"
)

// DeleteAfter is an elapsed duration or the next occurrence of a UTC cron schedule.
type DeleteAfter struct {
	Seconds *int64 `json:"seconds,omitempty" yaml:"seconds,omitempty"`
	Cron    string `json:"cron,omitempty" yaml:"cron,omitempty"`
}

func (d DeleteAfter) validate() error {
	if (d.Seconds != nil) == (d.Cron != "") {
		return invalid("delete_after", "requires exactly one of seconds or cron")
	}
	if d.Seconds != nil {
		if *d.Seconds < 0 || *d.Seconds > 3155760000 {
			return invalid("delete_after.seconds", "must be between 0 and 3155760000")
		}
		return nil
	}
	_, err := parseCron(d.Cron)
	return err
}

func (d DeleteAfter) Deadline(now time.Time) (time.Time, error) {
	if err := d.validate(); err != nil {
		return time.Time{}, err
	}
	if d.Seconds != nil {
		if *d.Seconds == 0 {
			return time.Time{}, nil
		}
		return now.UTC().Add(time.Duration(*d.Seconds) * time.Second), nil
	}
	return NextCron(d.Cron, now)
}

func NextCron(expression string, now time.Time) (time.Time, error) {
	schedule, err := parseCron(expression)
	if err != nil {
		return time.Time{}, err
	}
	return schedule.next(now)
}

type cronField struct {
	values   [60]bool
	wildcard bool
}

type cronSchedule [5]cronField

func parseCron(expression string) (cronSchedule, error) {
	var schedule cronSchedule
	parts := strings.Fields(expression)
	if len(parts) != len(schedule) {
		return schedule, invalid("delete_after.cron", "requires five UTC fields")
	}
	bounds := [...][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, part := range parts {
		field, ok := parseCronField(part, bounds[i][0], bounds[i][1])
		if !ok {
			return schedule, invalid("delete_after.cron", "contains an invalid field")
		}
		schedule[i] = field
	}
	schedule[4].values[0] = schedule[4].values[0] || schedule[4].values[7]
	return schedule, nil
}

func parseCronField(input string, min, max int) (cronField, bool) {
	var field cronField
	for _, group := range strings.Split(input, ",") {
		selection, every, divided := strings.Cut(group, "/")
		step := 1
		if divided {
			var err error
			step, err = strconv.Atoi(every)
			if err != nil || step < 1 || step > max-min+1 {
				return field, false
			}
		}
		lo, hi := min, max
		if selection == "*" {
			field.wildcard = true
		} else {
			start, end, ranged := strings.Cut(selection, "-")
			var err error
			lo, err = strconv.Atoi(start)
			if err != nil {
				return field, false
			}
			switch {
			case ranged:
				hi, err = strconv.Atoi(end)
				if err != nil {
					return field, false
				}
			case !divided:
				hi = lo
			}
		}
		if lo < min || hi > max || lo > hi {
			return field, false
		}
		for value := lo; value <= hi; value += step {
			field.values[value] = true
		}
	}
	return field, true
}

func (s cronSchedule) next(now time.Time) (time.Time, error) {
	now = now.UTC().Truncate(time.Minute)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	// Eight years cover the longest gap between leap days in the Gregorian calendar.
	limit := day.AddDate(8, 0, 1)
	for ; day.Before(limit); day = day.AddDate(0, 0, 1) {
		if !s[3].values[day.Month()] {
			continue
		}
		monthDay, weekDay := s[2].values[day.Day()], s[4].values[day.Weekday()]
		matchesDay := monthDay || weekDay
		if s[2].wildcard || s[4].wildcard {
			matchesDay = monthDay && weekDay
		}
		if !matchesDay {
			continue
		}
		for hour := range 24 {
			if !s[1].values[hour] {
				continue
			}
			for minute := range 60 {
				candidate := day.Add(time.Duration(hour*60+minute) * time.Minute)
				if s[0].values[minute] && candidate.After(now) {
					return candidate, nil
				}
			}
		}
	}
	return time.Time{}, invalid("delete_after.cron", "has no matching calendar date")
}
