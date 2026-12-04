package quic

import (
	"context"
	"testing"

	quicgo "github.com/xssnick/quic-go-ton"
)

func TestFloodStatsReportLocalDecisionsAndCurrentUsage(t *testing.T) {
	limits := DefaultLimits()
	limits.ReservedIncomingBytes = limits.MaxBufferedIncomingBytes / 2
	admission := newReceiveAdmission(limits)
	shared := newStreamAdmission(2, limits.MaxBufferedIncomingBytes)
	ordinary := newReceiveConnection(limits, admission, [32]byte{})
	reservation, err := ordinary.reserveSend(128, true)
	if err != nil {
		t.Fatal(err)
	}
	lease := ordinary.lease(shared)
	if err := lease.chargeBytes(1024); err != nil {
		t.Fatal(err)
	}
	admission.setReservedOnly(true)
	admission.observeClose(context.Canceled)
	admission.observeClose(&quicgo.ApplicationError{Remote: true, ErrorCode: 503})
	for _, code := range []quicgo.ApplicationErrorCode{200, 403, 429, 503} {
		admission.observeClose(&quicgo.ApplicationError{ErrorCode: code})
	}
	s := admission.stats(shared)
	if !s.ReservedOnly || s.OrdinaryEgressBytes != reservation.bytes || s.OrdinaryIncomingBytes != 1024 || s.ReservedIncomingBytes != 0 {
		t.Fatalf("unexpected active resources %+v", s)
	}
	if s.ClosedIdle != 1 || s.ClosedForbidden != 1 || s.ClosedChurn != 1 || s.ClosedOverloaded != 1 {
		t.Fatalf("unexpected local close counters %+v", s)
	}
	reservation.release()
	lease.release()
	s = admission.stats(shared)
	if s.OrdinaryEgressBytes != 0 || s.OrdinaryIncomingBytes != 0 || s.ReservedIncomingBytes != 0 {
		t.Fatalf("retained bytes after release %+v", s)
	}
}
