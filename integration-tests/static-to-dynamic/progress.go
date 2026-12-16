package statictodynamic

import routeconversion "github.com/confluentinc/kcp/integration-tests/route-conversion"

// AckedAndConsumedAfter counts the records the producer had acknowledged after
// afterMs (Unix ms, the clock the client tools log in) that a consumer read.
// Zero means the clients showed no progress through the converted route: every
// acknowledged record could have come from before the conversion.
func AckedAndConsumedAfter(acked map[string]routeconversion.ProducedRecord, consumed map[string]int, afterMs int64) int {
	n := 0
	for v, rec := range acked {
		if rec.TimestampMs > afterMs && consumed[v] > 0 {
			n++
		}
	}
	return n
}

// AnyOffsetAdvanced reports whether any topic partition's offset in after is
// strictly greater than its offset in before. A partition absent from before
// does not count: it has no pre-conversion value to advance past.
func AnyOffsetAdvanced(before, after map[string]map[int32]int64) bool {
	for topic, parts := range before {
		for p, o := range parts {
			if a, ok := after[topic][p]; ok && a > o {
				return true
			}
		}
	}
	return false
}
