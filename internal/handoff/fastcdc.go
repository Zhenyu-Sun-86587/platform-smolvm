package handoff

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"sync"
)

const (
	cdcMaskS uint64 = 0x0000d90303530000
	cdcMaskL uint64 = 0x0000d90003530000
)

var (
	gearOnce  sync.Once
	gearTable [256]uint64
)

func initGearTable() {
	gearOnce.Do(func() {
		var state uint64 = 0x706f636b68616e64 // "pockhand"
		for i := range gearTable {
			state += 0x9e3779b97f4a7c15
			z := state
			z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
			z = (z ^ (z >> 27)) * 0x94d049bb133111eb
			gearTable[i] = z ^ (z >> 31)
		}
	})
}

// FastCDCCut returns the length of the next content-defined chunk in buf.
// Parameters and Gear table are bit-identical to smolvm-agent's fastcdc_cut.
func FastCDCCut(buf []byte) int {
	if len(buf) <= CDCMinChunk {
		return len(buf)
	}
	initGearTable()
	maxLen := min(len(buf), CDCMaxChunk)
	normalPoint := min(CDCAvgChunk, maxLen)
	var fp uint64
	for i := CDCMinChunk; i < normalPoint; i++ {
		fp = (fp << 1) + gearTable[buf[i]]
		if fp&cdcMaskS == 0 {
			return i + 1
		}
	}
	for i := normalPoint; i < maxLen; i++ {
		fp = (fp << 1) + gearTable[buf[i]]
		if fp&cdcMaskL == 0 {
			return i + 1
		}
	}
	return maxLen
}

// HashFileWithCDC computes the full-file SHA-256 and, for files >= ChunkThreshold,
// the deterministic FastCDC chunk list in a single streaming pass.
func HashFileWithCDC(path string, size uint64) (string, []ChunkRef, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()

	whole := sha256.New()
	if size < ChunkThreshold {
		if _, err := io.Copy(whole, f); err != nil {
			return "", nil, err
		}
		return hex.EncodeToString(whole.Sum(nil)), nil, nil
	}

	var chunks []ChunkRef
	buf := make([]byte, CDCMaxChunk)
	filled := 0
	var offset uint64
	eof := false

	for {
		for filled < CDCMaxChunk && !eof {
			n, rerr := f.Read(buf[filled:])
			if n > 0 {
				filled += n
			}
			if rerr == io.EOF {
				eof = true
			} else if rerr != nil {
				return "", nil, rerr
			}
		}
		if filled == 0 {
			break
		}
		cut := FastCDCCut(buf[:filled])
		slice := buf[:cut]
		_, _ = whole.Write(slice)
		ch := sha256.Sum256(slice)
		chunks = append(chunks, ChunkRef{
			Offset: offset,
			Size:   uint32(cut),
			SHA256: hex.EncodeToString(ch[:]),
		})
		offset += uint64(cut)
		if cut < filled {
			copy(buf, buf[cut:filled])
		}
		filled -= cut
	}
	return hex.EncodeToString(whole.Sum(nil)), chunks, nil
}
