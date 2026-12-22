package rldp

// The recovery loop wakes every millisecond. A single warmed-up sender can
// already have more than 32 symbols' worth of tokens for that first tick.
// Limit synchronous work to four UDP batches and keep repair encoding in the
// recovery loop. ConsumePackets still enforces the actual token balance.
func (r *RLDP) initialFlightLimit(part *activeTransferPart, isV2 bool) int {
	const maxWarmSymbols = 4 * maxInitialFastSymbols
	initial := min(int(part.fastSeqnoTill), maxInitialFastSymbols)
	if !isV2 || part.fecSymbolsCount <= maxInitialFastSymbols {
		return initial
	}

	c := r.rateCtrl
	rtt := c.CurrentMinRTT()
	state := c.state.Load()
	if rtt <= 0 || (state != 0 && state != 2) || c.CurrentRTT() > 2*rtt+2 {
		return initial
	}

	// Require a substantial, low-loss ACK window and respect inflight_hi.
	total, lost, _ := c.LastLossSample()
	if total < 64<<10 || lost > total/50 {
		return initial
	}

	bytes := min(c.pacingRate.Load()/1000, c.hiInflight.Load())
	limit := min(int64(maxWarmSymbols), int64(part.fecSymbolsCount), bytes/int64(part.fecSymbolSize))
	if limit <= int64(initial) {
		return initial
	}

	// Let the round-robin sender distribute further tokens among transfers.
	r.mx.RLock()
	solo := len(r.activeTransfers) == 1
	r.mx.RUnlock()
	if !solo {
		return initial
	}

	return int(limit)
}
