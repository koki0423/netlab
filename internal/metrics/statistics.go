package metrics

import (
	"math"
	"sort"
)

// Statistics describes valid observed samples. Nil values represent missing data.
type Statistics struct {
	Count   int      `json:"count"`
	Missing int      `json:"missing"`
	Mean    *float64 `json:"mean"`
	Min     *float64 `json:"min"`
	Max     *float64 `json:"max"`
	StdDev  *float64 `json:"stddev"`
	P50     *float64 `json:"p50"`
	P95     *float64 `json:"p95"`
	P99     *float64 `json:"p99"`
}

// Summarize uses the population standard deviation and nearest-rank percentiles.
// Non-finite values are treated as missing so they cannot corrupt JSON output.
func Summarize(samples []*float64) Statistics {
	result := Statistics{}
	values := make([]float64, 0, len(samples))
	mean, m2 := 0.0, 0.0
	for _, sample := range samples {
		if sample == nil || math.IsNaN(*sample) || math.IsInf(*sample, 0) {
			result.Missing++
			continue
		}
		v := *sample
		values = append(values, v)
		delta := v - mean
		mean += delta / float64(len(values))
		m2 += delta * (v - mean)
	}
	result.Count = len(values)
	if result.Count == 0 {
		return result
	}
	sort.Float64s(values)
	min, max := values[0], values[len(values)-1]
	std := math.Sqrt(m2 / float64(result.Count))
	percentile := func(p float64) *float64 { v := values[int(math.Ceil(p*float64(len(values))))-1]; return &v }
	// Extremely large finite samples can still overflow intermediate arithmetic.
	// Preserve the observed range and percentiles but report unavailable aggregates.
	if !math.IsInf(mean, 0) && !math.IsNaN(mean) {
		result.Mean = &mean
	}
	if !math.IsInf(std, 0) && !math.IsNaN(std) {
		result.StdDev = &std
	}
	result.Min, result.Max = &min, &max
	result.P50, result.P95, result.P99 = percentile(.50), percentile(.95), percentile(.99)
	return result
}
