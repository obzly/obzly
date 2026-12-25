package sketch

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

const (
	hllDense  = 'd'
	hllSparse = 's'
)

// HLL is a dense HyperLogLog: one byte per register holding the largest rank
// (leading zeros + 1) seen. Distinct counts can't be added across hours, so
// rollups store the registers and a range merges them. DuckDB computes them
// (min of hash >> p per register, see RegisterSQL), so no hash ever leaves the scan.
type HLL struct {
	p    uint8
	regs []uint8
}

// NewHLL has 2^p registers: an error of about 1.04/sqrt(2^p).
func NewHLL(p uint8) *HLL {
	return &HLL{p: p, regs: make([]uint8, 1<<p)}
}

// RegisterSQL is column's register and smallest remainder, "AS r" and "AS w",
// for a query grouped by r.
func RegisterSQL(column string, p int) string {
	return fmt.Sprintf("(%s & %d) AS r, min(%s >> %d) AS w", column, (1<<p)-1, column, p)
}

// RegistersAggSQL packs RegisterSQL's rows into the text AddRegisters reads.
func RegistersAggSQL() string {
	return "string_agg(CAST(r AS VARCHAR) || ':' || CAST(w AS VARCHAR), ',') AS s"
}

func (s *HLL) Precision() uint8 { return s.p }

// AddMinW records register idx having seen w = hash >> p as its smallest
// remainder, the form RegisterSQL returns.
func (s *HLL) AddMinW(idx int, w uint64) {
	if idx < 0 || idx >= len(s.regs) {
		return
	}
	rank := uint8(64 - int(s.p) + 1)
	if w != 0 {
		rank = uint8(bits.LeadingZeros64(w) - int(s.p) + 1)
	}
	if rank > s.regs[idx] {
		s.regs[idx] = rank
	}
}

// AddRegisters parses DuckDB's "idx:w,idx:w" aggregate into s.
func (s *HLL) AddRegisters(text string) {
	for pair := range strings.SplitSeq(text, ",") {
		idxText, wText, ok := strings.Cut(pair, ":")
		if !ok {
			continue
		}
		idx, err := strconv.Atoi(idxText)
		if err != nil {
			continue
		}
		w, err := strconv.ParseUint(wText, 10, 64)
		if err != nil {
			continue
		}
		s.AddMinW(idx, w)
	}
}

// Merge folds other into s; a sketch of another precision is ignored.
func (s *HLL) Merge(other *HLL) {
	if other == nil || other.p != s.p {
		return
	}
	for i, rank := range other.regs {
		if rank > s.regs[i] {
			s.regs[i] = rank
		}
	}
}

// Estimate is the number of distinct values added, with linear counting
// for small cardinalities (no large-range correction: the hash is 64-bit).
func (s *HLL) Estimate() int64 {
	m := float64(len(s.regs))
	sum := 0.0
	zeros := 0
	for _, rank := range s.regs {
		sum += math.Ldexp(1, -int(rank))
		if rank == 0 {
			zeros++
		}
	}
	if zeros == len(s.regs) {
		return 0
	}
	alpha := 0.7213 / (1 + 1.079/m)
	estimate := alpha * m * m / sum
	if estimate <= 2.5*m && zeros > 0 {
		estimate = m * math.Log(m/float64(zeros))
	}
	return int64(math.Round(estimate))
}

// Encode stores s sparse (register index + rank pairs) while that is
// smaller than dense, which it is for the many low-traffic rows.
func (s *HLL) Encode() []byte {
	nonZero := 0
	for _, rank := range s.regs {
		if rank != 0 {
			nonZero++
		}
	}
	if nonZero == 0 {
		return nil
	}
	if nonZero*3 < len(s.regs) {
		out := make([]byte, 2, 2+nonZero*3)
		out[0], out[1] = hllSparse, s.p
		for i, rank := range s.regs {
			if rank != 0 {
				out = binary.BigEndian.AppendUint16(out, uint16(i))
				out = append(out, rank)
			}
		}
		return out
	}
	out := make([]byte, 2, 2+len(s.regs))
	out[0], out[1] = hllDense, s.p
	return append(out, s.regs...)
}

// ParseHLL reads Encode's bytes; nil or empty is an empty sketch of p.
func ParseHLL(data []byte, p uint8) (*HLL, error) {
	s := NewHLL(p)
	if len(data) == 0 {
		return s, nil
	}
	if len(data) < 2 || data[1] != p {
		return nil, ErrMalformed
	}
	switch data[0] {
	case hllDense:
		if len(data)-2 != len(s.regs) {
			return nil, ErrMalformed
		}
		copy(s.regs, data[2:])
	case hllSparse:
		body := data[2:]
		if len(body)%3 != 0 {
			return nil, ErrMalformed
		}
		for i := 0; i < len(body); i += 3 {
			idx := int(binary.BigEndian.Uint16(body[i:]))
			if idx >= len(s.regs) {
				return nil, ErrMalformed
			}
			s.regs[idx] = max(s.regs[idx], body[i+2])
		}
	default:
		return nil, ErrMalformed
	}
	return s, nil
}
