package sketch

import (
	"fmt"
	"math"
	"testing"

	"github.com/cespare/xxhash/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Precisions Web analytics uses.
const (
	totalPrecision = 12
	keyPrecision   = 8
)

func Test_HLLEstimate_ForKnownCardinalities_IsWithinTheExpectedError(t *testing.T) {
	for _, tc := range []struct {
		precision uint8
		distinct  int
		tolerance float64
	}{
		{totalPrecision, 10, 0.01}, {totalPrecision, 1_000, 0.04}, {totalPrecision, 50_000, 0.05},
		{keyPrecision, 40, 0.1}, {keyPrecision, 5_000, 0.2},
	} {
		s := NewHLL(tc.precision)
		for i := range tc.distinct {
			addHash(s, xxhash.Sum64String(fmt.Sprintf("visitor-%d", i)))
			addHash(s, xxhash.Sum64String(fmt.Sprintf("visitor-%d", i))) // repeats don't count
		}
		estimate := float64(s.Estimate())
		assert.InDelta(t, float64(tc.distinct), estimate, math.Max(1, tc.tolerance*float64(tc.distinct)),
			"p=%d, %d distinct", tc.precision, tc.distinct)
	}
}

func Test_HLLMerge_OfOverlappingHours_CountsEachVisitorOnce(t *testing.T) {
	first, second := NewHLL(totalPrecision), NewHLL(totalPrecision)
	for i := range 3000 {
		addHash(first, xxhash.Sum64String(fmt.Sprintf("v%d", i)))
	}
	for i := 2000; i < 5000; i++ {
		addHash(second, xxhash.Sum64String(fmt.Sprintf("v%d", i)))
	}
	first.Merge(second)
	assert.InDelta(t, 5000, first.Estimate(), 5000*0.04, "2000-2999 are in both hours")
}

func Test_HLLEncode_SparseAndDense_RoundTrips(t *testing.T) {
	sparse, dense := NewHLL(totalPrecision), NewHLL(keyPrecision)
	for i := range 20 {
		addHash(sparse, xxhash.Sum64String(fmt.Sprintf("s%d", i)))
	}
	for i := range 5000 {
		addHash(dense, xxhash.Sum64String(fmt.Sprintf("d%d", i)))
	}
	sparseBytes, denseBytes := sparse.Encode(), dense.Encode()
	assert.Equal(t, byte(hllSparse), sparseBytes[0])
	assert.Less(t, len(sparseBytes), 100, "20 visitors take a few bytes, not 4 KB")
	assert.Equal(t, byte(hllDense), denseBytes[0])

	decodedSparse, err := ParseHLL(sparseBytes, totalPrecision)
	require.NoError(t, err)
	assert.Equal(t, sparse.regs, decodedSparse.regs)
	decodedDense, err := ParseHLL(denseBytes, keyPrecision)
	require.NoError(t, err)
	assert.Equal(t, dense.regs, decodedDense.regs)

	empty, err := ParseHLL(nil, totalPrecision)
	require.NoError(t, err)
	assert.Zero(t, empty.Estimate())
	assert.Nil(t, NewHLL(totalPrecision).Encode())

	_, err = ParseHLL(denseBytes, totalPrecision)
	assert.ErrorIs(t, err, ErrMalformed, "another precision")
	_, err = ParseHLL([]byte{'x', totalPrecision}, totalPrecision)
	assert.ErrorIs(t, err, ErrMalformed)
}

func Test_HLLAddRegisters_FromDuckDBText_MatchesAddingHashes(t *testing.T) {
	direct, parsed := NewHLL(keyPrecision), NewHLL(keyPrecision)
	text := ""
	for i := range 50 {
		hash := xxhash.Sum64String(fmt.Sprintf("r%d", i))
		addHash(direct, hash)
		if text != "" {
			text += ","
		}
		text += fmt.Sprintf("%d:%d", hash&((1<<keyPrecision)-1), hash>>keyPrecision)
	}
	parsed.AddRegisters(text + ",garbage,7:x")
	assert.Equal(t, direct.regs, parsed.regs)
}

func addHash(s *HLL, hash uint64) {
	s.AddMinW(int(hash&((1<<s.p)-1)), hash>>s.p)
}
