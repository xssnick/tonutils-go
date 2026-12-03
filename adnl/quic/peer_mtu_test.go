package quic

import "testing"

func TestPeerMTUFollowsAuthenticatedIdentity(t *testing.T) {
	limits := DefaultLimits()
	admission := newReceiveAdmission(limits)
	trustedPeer := [32]byte{2}
	trusted := newReceiveConnection(limits, admission, trustedPeer)
	ordinary := newReceiveConnection(limits, admission, [32]byte{3})
	classify := PeerMTU(func(peer [32]byte) int64 {
		if peer == trustedPeer {
			return limits.MaxObjectSize + 1
		}
		return 2048
	})
	admission.peerMTU.Store(&classify)
	if ordinary.requestLimit(limits.MaxObjectSize) != 2048 || trusted.requestLimit(limits.MaxObjectSize) != limits.MaxObjectSize {
		t.Fatal("unexpected per-peer MTU")
	}
	admission.peerMTU.Store(nil)
	if ordinary.requestLimit(limits.MaxObjectSize) != limits.MaxObjectSize {
		t.Fatal("connection retained withdrawn policy")
	}
}
