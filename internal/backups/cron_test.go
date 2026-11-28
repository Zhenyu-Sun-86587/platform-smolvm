package backups

import (
	"testing"
	"time"
)

func TestM12CronUTCAndCalendarSemantics(t *testing.T) {
	base := time.Date(2026, time.November, 28, 13, 32, 40, 0, time.UTC)
	for _, sample := range []struct{ expression, want string }{
		{"*/15 13-14 * * SAT", "2026-11-28T13:45:00Z"},
		{"0 3 29 FEB *", "2028-02-29T03:00:00Z"},
		{"0 3 * * 7", "2026-11-29T03:00:00Z"},
		{"0 3 30 * MON", "2026-11-30T03:00:00Z"},
	} {
		s := MachineScheduleSpec{Cron: sample.expression, RetentionSeconds: 120}
		if err := s.Normalize(); err != nil {
			t.Fatal(err)
		}
		next, err := s.Next(base)
		if err != nil || next.Format(time.RFC3339) != sample.want {
			t.Fatalf("%s: next=%v, err=%v", sample.expression, next, err)
		}
	}
	for _, raw := range []string{"* * * *", "*/0 * * * *", "0 24 * * *", "0 3 31 FEB *", "0 3 * * 9"} {
		if _, err := (MachineScheduleSpec{Cron: raw}).Next(base); err == nil {
			t.Fatalf("accepted invalid cron %q", raw)
		}
	}
}
