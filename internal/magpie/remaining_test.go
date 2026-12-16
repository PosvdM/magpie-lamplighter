package magpie

import (
	"math"
	"testing"
)

// A share used that is not a number gives no NaN remaining, which
// state.json could not store.
func TestRemainingIsFinite(t *testing.T) {
	for _, used := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := remaining(used); math.IsNaN(got) || got < 0 || got > 100 {
			t.Errorf("remaining(%v) = %v", used, got)
		}
	}
}
