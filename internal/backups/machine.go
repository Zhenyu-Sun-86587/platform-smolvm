package backups

import (
	"fmt"
	"strings"
	"time"

	"sandbox-platform/internal/registry"
)

const maxScheduleSeconds = int64(1<<63-1) / int64(time.Second)

type MachineScheduleSpec struct {
	IntervalSeconds  int64  `json:"interval_seconds,omitempty"`
	Cron             string `json:"cron,omitempty"`
	RetentionSeconds int64  `json:"retention_seconds"`
}

type MachineSchedule struct {
	MachineScheduleSpec
	Enabled  bool       `json:"enabled"`
	Revision int64      `json:"revision"`
	NextAt   *time.Time `json:"next_at,omitempty"`
}

func (s *MachineScheduleSpec) Normalize() error {
	s.Cron = strings.Join(strings.Fields(s.Cron), " ")
	if (s.IntervalSeconds == 0) == (s.Cron == "") || s.IntervalSeconds < 0 ||
		s.IntervalSeconds > maxScheduleSeconds || s.RetentionSeconds < 1 || s.RetentionSeconds > maxScheduleSeconds {
		return fmt.Errorf("%w: choose one positive interval or five-field cron and a positive retention in seconds", registry.ErrInvalid)
	}
	return nil
}

func (s MachineScheduleSpec) Next(at time.Time) (time.Time, error) {
	if s.IntervalSeconds > 0 {
		return at.UTC().Add(time.Duration(s.IntervalSeconds) * time.Second), nil
	}
	cron, err := parseMachineCron(s.Cron)
	if err != nil {
		return time.Time{}, err
	}
	next := cron.next(at)
	if next.IsZero() {
		return time.Time{}, fmt.Errorf("%w: backup cron has no matching date", registry.ErrInvalid)
	}
	return next, nil
}
