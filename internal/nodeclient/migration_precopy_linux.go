package nodeclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"strconv"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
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
	if m.Source == nil || m.Target == nil {
		return
	}
	abortCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	srcStep := migrationWire(rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationInspectSource, Hold: inspect})
	dstStep := migrationWire(rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationPreflightTarget, Hold: inspect})
	_, _ = call[nodeproto.MigrationPrecopyAbortRequest, nodeproto.WorkerResult[nodeproto.Empty]](
		abortCtx, m.Source, nodeproto.MigrationPrecopyAbortPath, nodeproto.MigrationPrecopyAbortRequest{Step: srcStep, Side: "source"},
	)
	_, _ = call[nodeproto.MigrationPrecopyAbortRequest, nodeproto.WorkerResult[nodeproto.Empty]](
		abortCtx, m.Target, nodeproto.MigrationPrecopyAbortPath, nodeproto.MigrationPrecopyAbortRequest{Step: dstStep, Side: "target"},
	)
}

func (m MigrationControl) PrecopyMigration(ctx context.Context, ticket rt.MigrationTicket, inspect *rt.MigrationReceipt) (json.RawMessage, error) {
	cfg := loadPrecopyConfig()
	started := time.Now()
	summary := PrecopySummary{Attempted: true}
	srcStep := migrationWire(rt.MigrationStepRequest{Ticket: ticket, Step: rt.MigrationInspectSource, Hold: inspect})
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
			m.AbortPrecopy(context.Background(), ticket, inspect)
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
		roundOut, err := m.runPrecopyRound(ctx, srcStep, dstStep, round, roundMax)
		roundMS := time.Since(roundStart).Milliseconds()
		if err != nil {
			if ctx.Err() != nil {
				m.AbortPrecopy(context.Background(), ticket, inspect)
				return nil, ctx.Err()
			}
			return abortAndFallback("round_error: " + err.Error())
		}

		summary.TotalWireBytes += roundOut.WireBytes
		summary.Rounds = append(summary.Rounds, PrecopyRoundStat{roundOut, roundMS})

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

func (m MigrationControl) runPrecopyRound(ctx context.Context, srcStep, dstStep nodeproto.MigrationStep, round uint32, maxBytes uint64) (nodeproto.MigrationPrecopyRoundSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	srcIn := nodeproto.MigrationPrecopyRoundRequest{Step: srcStep, Round: round, MaxBytes: maxBytes}
	srcNode, srcCheck, err := m.Source.client.requestIdentity(ctx, nodeproto.MigrationPrecopyRoundPath, srcIn)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	dstNode, dstCheck, err := m.Target.client.requestIdentity(ctx, nodeproto.MigrationPrecopyReceivePath, dstStep)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	srcRaw, err := marshalEnvelope(m.Source.client, srcNode, m.Source.scope, srcIn, 0)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, rt.ErrInvalid
	}
	dstRaw, err := marshalEnvelope(m.Target.client, dstNode, m.Target.scope, dstStep, nodeproto.ControlRequestLimit)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, rt.ErrInvalid
	}
	srcResp, err := m.Source.client.postStream(ctx, cancel, nodeproto.MigrationPrecopyRoundPath, "application/json", bytes.NewReader(srcRaw), srcCheck, false, true)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	defer srcResp.Body.Close()
	if srcResp.Header.Get("Content-Type") != "application/octet-stream" {
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeUnavailable}
	}
	prefix := binary.BigEndian.AppendUint32(nil, uint32(len(dstRaw)))
	piped := io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(dstRaw), srcResp.Body)
	dstResp, err := m.Target.client.postStream(ctx, cancel, nodeproto.MigrationPrecopyReceivePath, "application/octet-stream", piped, dstCheck, false, true)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	defer dstResp.Body.Close()
	result, err := decodeWorkerResult[nodeproto.MigrationPrecopyRoundSummary](dstResp.Body, false)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	if result.Fault != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, migrationFault(result.Fault)
	}
	return result.Value, nil
}
