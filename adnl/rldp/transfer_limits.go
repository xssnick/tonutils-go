package rldp

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
)

const (
	maxInboundTransfersPerIP = 1500

	// A much cheaper, separate budget for 15 seconds of duplicate protection.
	// Reserve a record at admission: evicting an unexpired ID to make room
	// would let a duplicate trigger the application handler a second time.
	maxRetainedTransferIDs = 32 << 10
)

// ErrTooManyInboundTransfers is returned when the active decoder budget or the
// separate budget for duplicate protection is exhausted.
var ErrTooManyInboundTransfers = errors.New("too many inbound RLDP transfers from remote IP")

type inboundTransferCounts struct {
	active    int
	completed int
}

// A peer can open several ADNL connections using different keys and ports.
// Share admission by IP so those connections cannot multiply the limit.
var inboundTransfers = struct {
	sync.Mutex
	byIP map[netip.Addr]inboundTransferCounts
}{byIP: make(map[netip.Addr]inboundTransferCounts)}

func acquireInboundTransfer(ip netip.Addr) error {
	inboundTransfers.Lock()
	defer inboundTransfers.Unlock()

	counts := inboundTransfers.byIP[ip]
	if counts.active >= maxInboundTransfersPerIP || counts.active+counts.completed >= maxRetainedTransferIDs {
		return fmt.Errorf("%w: %s", ErrTooManyInboundTransfers, ip)
	}

	counts.active++
	inboundTransfers.byIP[ip] = counts
	return nil
}

func releaseInboundTransfer(ip netip.Addr, keepReceipt bool) {
	inboundTransfers.Lock()
	defer inboundTransfers.Unlock()

	counts := inboundTransfers.byIP[ip]
	counts.active--
	if keepReceipt {
		counts.completed++
	}
	if counts == (inboundTransferCounts{}) {
		delete(inboundTransfers.byIP, ip)
	} else {
		inboundTransfers.byIP[ip] = counts
	}
}

func releaseInboundReceipt(ip netip.Addr) {
	inboundTransfers.Lock()
	defer inboundTransfers.Unlock()

	counts := inboundTransfers.byIP[ip]
	counts.completed--
	if counts == (inboundTransferCounts{}) {
		delete(inboundTransfers.byIP, ip)
	} else {
		inboundTransfers.byIP[ip] = counts
	}
}
