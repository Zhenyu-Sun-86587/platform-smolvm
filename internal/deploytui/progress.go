package deploytui

import (
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"sandbox-platform/internal/deployops"
)

func progressBar(value, total, width int) string {
	full := 0
	if total > 0 {
		full = min(width, max(0, width*value/total))
	}
	return strings.Repeat("█", full) + strings.Repeat("░", width-full)
}

func percent(p deployops.Progress) int {
	if p.Total <= 0 {
		return 0
	}
	return min(100, int(100*float64(p.Bytes)/float64(p.Total)))
}

func byteUnit(n float64) (float64, string) {
	switch {
	case n >= 1<<20:
		return 1 << 20, "MiB"
	case n >= 1<<10:
		return 1 << 10, "KiB"
	default:
		return 1, "B"
	}
}

func transferStats(p deployops.Progress) string {
	if p.Total == 0 {
		return ""
	}
	scale, unit := byteUnit(float64(max(p.Bytes, p.Total)))
	amount := fmt.Sprintf("%.0f %s", float64(p.Bytes)/scale, unit)
	if p.Total > 0 {
		amount = fmt.Sprintf("%d%% · %.0f / %.0f %s", percent(p), float64(p.Bytes)/scale, float64(p.Total)/scale, unit)
	}
	if p.BytesPerSecond > 0 {
		scale, unit = byteUnit(p.BytesPerSecond)
		amount += fmt.Sprintf(" · %.1f %s/s", p.BytesPerSecond/scale, unit)
		if p.Total > 0 {
			secs := int64(math.Ceil(float64(max(0, p.Total-p.Bytes)) / p.BytesPerSecond))
			amount += fmt.Sprintf(" · ETA %02d:%02d", secs/60, secs%60)
		}
	}
	return amount
}

// Plain output logs a phase change, each ten-percent milestone, or a
// five-second update for slower and unknown-length transfers.
type progressLog struct {
	previous deployops.Progress
	last     time.Time
}

func (l *progressLog) write(w io.Writer, p deployops.Progress, now time.Time) {
	if p.Phase == l.previous.Phase && now.Sub(l.last) < 5*time.Second &&
		percent(p)/10 == percent(l.previous)/10 && !(p.Complete && p.Bytes != l.previous.Bytes) {
		return
	}
	line := p.Phase
	if stats := transferStats(p); stats != "" {
		line += "  " + stats
	}
	fmt.Fprintln(w, "  "+line)
	l.previous, l.last = p, now
}
