package nodeclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
	wc "sandbox-platform/internal/runtime/workerclient"
)

type PrecopyRoundStat struct {
	nodeproto.MigrationPrecopyRoundSummary
	RoundMS int64 `json:"round_ms"`
}

type PrecopySummary struct {
	Attempted      bool               `json:"attempted"`
	Completed      bool               `json:"completed"`
	StopReason     string             `json:"stop_reason"`
	FallbackReason string             `json:"fallback_reason,omitempty"`
	TotalWireBytes uint64             `json:"total_wire_bytes"`
	TotalMS        int64              `json:"total_ms"`
	Rounds         []PrecopyRoundStat `json:"rounds,omitempty"`
}

type precopyConfig struct {
	maxRounds        uint32
	maxDuration      time.Duration
	maxBytes         uint64
	roundMaxBytes    uint64
	targetDirtyBytes uint64
	minReductionPct  uint64
}

func envUint64(name string, def, minVal, maxVal uint64) uint64 {
	v, err := strconv.ParseUint(os.Getenv(name), 10, 64)
	if err != nil {
		return def
	}
	return min(max(v, minVal), maxVal)
}

func loadPrecopyConfig() precopyConfig {
	return precopyConfig{
		maxRounds:        uint32(envUint64("PLATFORM_MIGRATION_PRECOPY_MAX_ROUNDS", 8, 1, 32)),
		maxDuration:      time.Duration(envUint64("PLATFORM_MIGRATION_PRECOPY_MAX_DURATION_MS", 12000, 50, 60000)) * time.Millisecond,
		maxBytes:         envUint64("PLATFORM_MIGRATION_PRECOPY_MAX_BYTES", 1<<30, 1<<20, 8<<30),
		roundMaxBytes:    envUint64("PLATFORM_MIGRATION_PRECOPY_ROUND_MAX_BYTES", 128<<20, 1<<20, 512<<20),
		targetDirtyBytes: envUint64("PLATFORM_MIGRATION_PRECOPY_TARGET_DIRTY_BYTES", 4<<20, 64<<10, 64<<20),
		minReductionPct:  envUint64("PLATFORM_MIGRATION_PRECOPY_MIN_REDUCTION_PCT", 75, 10, 99),
	}
}

func (m MigrationControl) CanPrecopyMigration() bool {
	if m.Source == nil || m.Target == nil || os.Getenv("PLATFORM_DISABLE_MIGRATION_PRECOPY") != "" {
		return false
	}
	return m.Source.routeInfo().MigrationRamPrecopy && m.Target.routeInfo().MigrationRamPrecopy
}

func (m MigrationControl) AbortPrecopy(ctx context.Context, ticket rt.MigrationTicket, inspect *rt.MigrationReceipt) {
	if m.Source == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	step := migrationWire(rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationInspectSource, Hold: inspect})
	_, _ = call[nodeproto.MigrationStep, nodeproto.WorkerResult[nodeproto.Empty]](ctx, m.Source, nodeproto.MigrationPrecopyAbortPath, step)
}

func (m MigrationControl) PrecopyMigration(ctx context.Context, ticket rt.MigrationTicket, inspect *rt.MigrationReceipt) (json.RawMessage, error) {
	cfg := loadPrecopyConfig()
	started := time.Now()
	summary := PrecopySummary{Attempted: true}
	dstStep := migrationWire(rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationPreflightTarget, Hold: inspect})

	abortAndFallback := func(reason string) (json.RawMessage, error) {
		m.AbortPrecopy(context.Background(), ticket, inspect)
		summary.Completed = false
		summary.StopReason = "fallback"
		summary.FallbackReason = reason
		summary.TotalMS = time.Since(started).Milliseconds()
		log.Printf("migration %s precopy fallback: reason=%q rounds=%d wire_bytes=%d total_ms=%d",
			ticket.ID, reason, len(summary.Rounds), summary.TotalWireBytes, summary.TotalMS)
		raw, err := json.Marshal(summary)
		return raw, err
	}

	var baselineDone bool
	var prevDeltaDirtyPages, lastDeltaDirtyPages uint64
	var deltaRounds int
	finish := func(reason string) { summary.Completed, summary.StopReason = true, reason }

	for round := uint32(1); round <= cfg.maxRounds; round++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if round > 1 {
			if time.Since(started) >= cfg.maxDuration {
				if baselineDone {
					finish("time_budget_after_baseline")
					break
				}
				return abortAndFallback("time_budget_exhausted_before_baseline")
			}
			if summary.TotalWireBytes >= cfg.maxBytes {
				if baselineDone {
					finish("byte_budget_after_baseline")
					break
				}
				return abortAndFallback("byte_budget_exhausted_before_baseline")
			}
		}

		roundMax := cfg.roundMaxBytes
		if summary.TotalWireBytes < cfg.maxBytes {
			roundMax = min(roundMax, cfg.maxBytes-summary.TotalWireBytes)
		}
		roundMax = max(roundMax, 1<<20)

		roundStart := time.Now()
		roundOut, err := migrationSend[nodeproto.MigrationPrecopyRoundSummary](ctx, m, dstStep, round, roundMax)
		roundMS := time.Since(roundStart).Milliseconds()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var fault *wc.Fault
			if errors.As(err, &fault) && fault.Code == "E_CAPTURE_LOST" {
				return nil, errors.Join(rt.ErrInvalid, err)
			}
			return abortAndFallback("round_error: " + err.Error())
		}

		summary.TotalWireBytes += roundOut.WireBytes
		summary.Rounds = append(summary.Rounds, PrecopyRoundStat{roundOut, roundMS})

		if roundOut.Round != round {
			return abortAndFallback("target round differs")
		}

		if roundOut.Tainted {
			reason := "tainted"
			if roundOut.TaintReason != nil && *roundOut.TaintReason != "" {
				reason = "tainted: " + *roundOut.TaintReason
			}
			return abortAndFallback(reason)
		}

		dirtyBytes := roundOut.CombinedDirtyPages * 4096
		if !baselineDone {
			if roundOut.RemainingPendingChunks == 0 {
				baselineDone = true
				switch {
				case round == 1 && roundOut.WireBytes == 0 && roundOut.CombinedDirtyPages == 0:
					finish("converged_zero")
				case round >= 2 && dirtyBytes <= cfg.targetDirtyBytes:
					finish("converged")
				case round == cfg.maxRounds:
					finish("baseline_complete")
				}
				if summary.Completed {
					break
				}
			}
			continue
		}

		deltaRounds++
		lastDeltaDirtyPages = roundOut.CombinedDirtyPages
		if roundOut.RemainingPendingChunks == 0 && dirtyBytes <= cfg.targetDirtyBytes {
			finish("converged")
			break
		}
		if deltaRounds >= 2 && prevDeltaDirtyPages > 0 && dirtyBytes > cfg.targetDirtyBytes &&
			roundOut.CombinedDirtyPages*100 > prevDeltaDirtyPages*cfg.minReductionPct {
			return abortAndFallback(fmt.Sprintf("non_convergent_high_dirty_rate (prev_pages=%d cur_pages=%d)", prevDeltaDirtyPages, roundOut.CombinedDirtyPages))
		}
		prevDeltaDirtyPages = roundOut.CombinedDirtyPages
	}

	if !summary.Completed {
		if !baselineDone {
			return abortAndFallback("max_rounds_before_baseline")
		}
		if deltaRounds > 0 && lastDeltaDirtyPages*4096 > cfg.targetDirtyBytes*4 {
			return abortAndFallback(fmt.Sprintf("non_convergent_at_max_rounds (dirty_pages=%d)", lastDeltaDirtyPages))
		}
		finish("max_rounds_after_baseline")
	}

	summary.TotalMS = time.Since(started).Milliseconds()
	log.Printf("migration %s precopy done: stop=%s rounds=%d wire_bytes=%d total_ms=%d",
		ticket.ID, summary.StopReason, len(summary.Rounds), summary.TotalWireBytes, summary.TotalMS)
	return json.Marshal(summary)
}
