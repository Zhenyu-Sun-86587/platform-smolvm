package nodeclient

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"sandbox-platform/internal/nodeproto"
	rt "sandbox-platform/internal/runtime"
)

type PrecopyRoundStat struct {
	Round                  uint32 `json:"round"`
	ManualProtect          bool   `json:"manual_protect"`
	KvmDirtyPages          uint64 `json:"kvm_dirty_pages"`
	UserspaceDirtyPages    uint64 `json:"userspace_dirty_pages"`
	CombinedDirtyPages     uint64 `json:"combined_dirty_pages"`
	RepeatedDirtyPages     uint64 `json:"repeated_dirty_pages"`
	DirtyChunksThisRound   int    `json:"dirty_chunks_this_round"`
	RemainingPendingChunks int    `json:"remaining_pending_chunks"`
	ZeroChunksCount        int    `json:"zero_chunks_count"`
	WireChunks             int    `json:"wire_chunks"`
	WireBytes              uint64 `json:"wire_bytes"`
	ChunksStored           int    `json:"chunks_stored"`
	HarvestUS              uint64 `json:"harvest_us"`
	ReadUS                 uint64 `json:"read_us"`
	CompressUS             uint64 `json:"compress_us"`
	VerifyUS               uint64 `json:"verify_us"`
	RoundMS                int64  `json:"round_ms"`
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
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return def
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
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
	var prevDeltaDirtyPages uint64
	var lastDeltaDirtyPages uint64
	var deltaRounds int

	for round := uint32(1); round <= cfg.maxRounds; round++ {
		if ctx.Err() != nil {
			m.AbortPrecopy(context.Background(), ticket, inspect)
			return nil, ctx.Err()
		}
		if round > 1 {
			if time.Since(started) >= cfg.maxDuration {
				if baselineDone {
					summary.Completed = true
					summary.StopReason = "time_budget_after_baseline"
					break
				}
				return abortAndFallback("time_budget_exhausted_before_baseline")
			}
			if summary.TotalWireBytes >= cfg.maxBytes {
				if baselineDone {
					summary.Completed = true
					summary.StopReason = "byte_budget_after_baseline"
					break
				}
				return abortAndFallback("byte_budget_exhausted_before_baseline")
			}
		}

		roundMax := cfg.roundMaxBytes
		if summary.TotalWireBytes < cfg.maxBytes {
			rem := cfg.maxBytes - summary.TotalWireBytes
			if rem < roundMax {
				roundMax = rem
			}
		}
		if roundMax < 1<<20 {
			roundMax = 1 << 20
		}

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
		summary.Rounds = append(summary.Rounds, PrecopyRoundStat{
			Round:                  roundOut.Round,
			ManualProtect:          roundOut.ManualProtect,
			KvmDirtyPages:          roundOut.KvmDirtyPages,
			UserspaceDirtyPages:    roundOut.UserspaceDirtyPages,
			CombinedDirtyPages:     roundOut.CombinedDirtyPages,
			RepeatedDirtyPages:     roundOut.RepeatedDirtyPages,
			DirtyChunksThisRound:   roundOut.DirtyChunksThisRound,
			RemainingPendingChunks: roundOut.RemainingPendingChunks,
			ZeroChunksCount:        roundOut.ZeroChunksCount,
			WireChunks:             roundOut.WireChunks,
			WireBytes:              roundOut.WireBytes,
			ChunksStored:           roundOut.ChunksStored,
			HarvestUS:              roundOut.HarvestUS,
			ReadUS:                 roundOut.ReadUS,
			CompressUS:             roundOut.CompressUS,
			VerifyUS:               roundOut.VerifyUS,
			RoundMS:                roundMS,
		})

		if roundOut.Tainted {
			reason := "tainted"
			if roundOut.TaintReason != nil && *roundOut.TaintReason != "" {
				reason = "tainted: " + *roundOut.TaintReason
			}
			return abortAndFallback(reason)
		}

		if !baselineDone {
			if roundOut.RemainingPendingChunks == 0 {
				baselineDone = true
				dirtyBytes := roundOut.CombinedDirtyPages * 4096
				if round == 1 && roundOut.WireBytes == 0 && roundOut.CombinedDirtyPages == 0 {
					summary.Completed = true
					summary.StopReason = "converged_zero"
					break
				}
				if round >= 2 && dirtyBytes <= cfg.targetDirtyBytes {
					summary.Completed = true
					summary.StopReason = "converged"
					break
				}
				if round == cfg.maxRounds {
					summary.Completed = true
					summary.StopReason = "baseline_complete"
					break
				}
			}
			continue
		}

		deltaRounds++
		dirtyBytes := roundOut.CombinedDirtyPages * 4096
		lastDeltaDirtyPages = roundOut.CombinedDirtyPages
		if roundOut.RemainingPendingChunks == 0 && dirtyBytes <= cfg.targetDirtyBytes {
			summary.Completed = true
			summary.StopReason = "converged"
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
		summary.Completed = true
		summary.StopReason = "max_rounds_after_baseline"
	}

	summary.TotalMS = time.Since(started).Milliseconds()
	log.Printf("migration %s precopy done: stop=%s rounds=%d wire_bytes=%d total_ms=%d",
		ticket.ID, summary.StopReason, len(summary.Rounds), summary.TotalWireBytes, summary.TotalMS)
	raw, err := json.Marshal(summary)
	return raw, err
}

func (m MigrationControl) runPrecopyRound(
	ctx context.Context,
	srcStep nodeproto.MigrationStep,
	dstStep nodeproto.MigrationStep,
	round uint32,
	maxBytes uint64,
) (nodeproto.MigrationPrecopyRoundSummary, error) {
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

	srcRaw, err := json.Marshal(nodeproto.Envelope[nodeproto.MigrationPrecopyRoundRequest]{
		Protocol: nodeproto.Version, Authority: m.Source.client.authority, Node: srcNode, Route: m.Source.scope, Request: srcIn,
	})
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, rt.ErrInvalid
	}
	dstRaw, err := json.Marshal(nodeproto.Envelope[nodeproto.MigrationStep]{
		Protocol: nodeproto.Version, Authority: m.Target.client.authority, Node: dstNode, Route: m.Target.scope, Request: dstStep,
	})
	if err != nil || len(dstRaw) > nodeproto.ControlRequestLimit {
		return nodeproto.MigrationPrecopyRoundSummary{}, rt.ErrInvalid
	}

	var srcSending atomic.Bool
	srcReq, err := http.NewRequestWithContext(tracePeer(ctx, cancel, &srcSending), http.MethodPost,
		m.Source.client.endpoint+nodeproto.MigrationPrecopyRoundPath, bytes.NewReader(srcRaw))
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	srcReq.GetBody = nil
	srcReq.Header.Set("Content-Type", "application/json")
	if srcCheck != nil {
		go watchAuthority(ctx.Done(), time.Time{}, cancel, srcCheck)
	}
	srcResp, err := m.Source.client.stream.Do(srcReq)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, transportError(false)
	}
	defer srcResp.Body.Close()
	if srcResp.TLS == nil || nodeproto.PeerDeadline(srcResp.TLS.VerifiedChains).IsZero() {
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	}
	if srcResp.StatusCode != http.StatusOK {
		var failure nodeproto.Failure
		if json.NewDecoder(io.LimitReader(srcResp.Body, 4096)).Decode(&failure) == nil && failure.Code != "" {
			return nodeproto.MigrationPrecopyRoundSummary{}, &failure
		}
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeUnavailable}
	}
	if srcResp.Header.Get("Content-Type") != "application/octet-stream" {
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeUnavailable}
	}

	prefix := binary.BigEndian.AppendUint32(nil, uint32(len(dstRaw)))
	pipedBody := io.MultiReader(bytes.NewReader(prefix), bytes.NewReader(dstRaw), srcResp.Body)
	var dstSending atomic.Bool
	dstReq, err := http.NewRequestWithContext(tracePeer(ctx, cancel, &dstSending), http.MethodPost,
		m.Target.client.endpoint+nodeproto.MigrationPrecopyReceivePath, pipedBody)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, err
	}
	dstReq.GetBody = nil
	dstReq.Header.Set("Content-Type", "application/octet-stream")
	if dstCheck != nil {
		go watchAuthority(ctx.Done(), time.Time{}, cancel, dstCheck)
	}
	dstResp, err := m.Target.client.stream.Do(dstReq)
	if err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, transportError(false)
	}
	defer dstResp.Body.Close()
	if dstResp.TLS == nil || nodeproto.PeerDeadline(dstResp.TLS.VerifiedChains).IsZero() {
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeAuthority}
	}
	decoder := json.NewDecoder(io.LimitReader(dstResp.Body, nodeproto.ControlReplyLimit))
	if dstResp.StatusCode != http.StatusOK {
		var failure nodeproto.Failure
		if decoder.Decode(&failure) == nil && failure.Code != "" {
			return nodeproto.MigrationPrecopyRoundSummary{}, &failure
		}
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeUnavailable}
	}
	var result nodeproto.WorkerResult[nodeproto.MigrationPrecopyRoundSummary]
	if err := decoder.Decode(&result); err != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, &nodeproto.Failure{Code: nodeproto.CodeUnavailable}
	}
	if result.Fault != nil {
		return nodeproto.MigrationPrecopyRoundSummary{}, migrationFault(result.Fault)
	}
	return result.Value, nil
}
