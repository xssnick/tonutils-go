package rldp

import (
	"sort"
	"sync/atomic"
)

// Small transfers often complete before feedback can influence the sender.
const adaptiveRepairMinSymbols = 64

// repairTimeout is how long to wait for feedback on a sent symbol. The margin
// over RTT absorbs jitter and the batching of confirmations.
func repairTimeout(rtt int64) int64 {
	rtt = min(160, max(8, rtt))
	return rtt + max(2, rtt/8)
}

// MaxSeqno in ConfirmV2 is exclusive. These counters are advisory: packets can
// be reordered, and the sender can observe a confirmation during an update.
func (p *activeTransferPart) repairLoss(sent uint32) (observed, missing int64) {
	seq := atomic.LoadUint32(&p.lastConfirmSeqnoProcessed)
	received := atomic.LoadUint32(&p.lastConfirmRecvProcessed)
	if seq > sent || received > seq {
		return 0, 0
	}
	return int64(seq), int64(seq - received)
}

// Avoid sending more repairs while the initial ~3% redundancy and Complete
// are in flight. Skip the wait if the peer is already reporting higher loss.
func (p *activeTransferPart) repairDelay(sent uint32, rtt int64) int64 {
	observed, missing := p.repairLoss(sent)
	if observed >= 32 && missing*100 > observed*3 {
		return 0
	}
	return repairTimeout(rtt)
}

// Cap the existing pacing quantum by the estimated symbol deficit plus a
// small decoding margin. Keep probing if the final Complete was lost.
func (p *activeTransferPart) repairBudget(sent uint32, quantum, now, rtt int64) int64 {
	observed, missing := p.repairLoss(sent)

	// Confirmations stop at the last symbol the peer has seen, so losing the end
	// of a flight never shows up in them. Symbols above that point which stayed
	// unanswered for too long are lost too. They were sent in seqno order.
	unconfirmed := int(int64(sent) - observed)
	missing += int64(sort.Search(unconfirmed, func(i int) bool {
		at, ok := p.sendClock.SentAt(uint32(observed) + uint32(i))
		// The clock forgets only symbols older than its whole window.
		return ok && now-at <= repairTimeout(rtt)
	}))

	deficit := int64(p.fecSymbolsCount) + missing - int64(sent)
	return min(quantum, max(2, deficit+3))
}
