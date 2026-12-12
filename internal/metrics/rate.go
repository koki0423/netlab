package metrics

import "time"

// Rate returns nil when counters reset or the interval is invalid.
func Rate(previous, current uint64, elapsed time.Duration) *float64 {
	if current < previous || elapsed <= 0 {
		return nil
	}
	v := float64(current-previous) * 8 / elapsed.Seconds()
	return &v
}
