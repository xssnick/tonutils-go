package secp256k1

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

const (
	testHash = "5e9c8e18821465cc383e4ddb2631a1849b0d0cf1d9758f64f3302490e04f560b"
	testX    = "acd484e2f0c7f65309ad178a9f559abde09796974c57e714c35f110dfc27ccbe" // x of 9*G, whose y is odd
	testPub  = "046930f46dd0b16d866d59d1054aa63298b357499cd1862ef16f3f55f1cafceb82f8fcdfbfe88d36edf9cd2d3c99c8d451b3b4a14091da40d00e9333c3d37fe6ab"
	allOnes  = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()

	data, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func bytes32(v *big.Int) []byte {
	return v.FillBytes(make([]byte, 32))
}

func TestRecoverUncompressedVectors(t *testing.T) {
	const (
		r0 = "989c0b76cb563971fdc9bef31ec06c3560f3249d6ee9e5d83c57625596e05f6f"
		s0 = "aeb3502dc5d5eb55168445f30affa63d76c018b17fd164610678f2154e01cd23"
		r1 = "f991f944d1e1954a7fc8b9bf62e0d78f015f4c07762d505e20e6c45260a3661b"
		s1 = "cabf36b5f530c0788fed7d57cae642fd71caf19a87d9cfca05f90313bd98d1b2"
	)
	n := curveN.Text(16)

	for _, tc := range []struct {
		name string
		hash string
		r, s string
		v    byte
		want string
	}{
		{"even y", testHash, r0, s0, 0, testPub},
		{"odd y", testHash, r1, s1, 1, testPub},
		{"x above order, even y", testHash, "2", testHash, 2, "04c6b4d51c3fb66a71bda7b6a8dc3ac16566f02ed4e4d4b1b35dc08d859d9bc51db3aa569559aec8ea348f9471c94c946012e95ba1778051da6ef245d25294acf6"},
		{"x above order, odd y", testHash, "2", testHash, 3, "04f161edbee094e2d6b4ff987305b94543dfa3058997a92dd6f30f1f6a98ab4eb1e2c554c452f96e956ffaeaeb490e61bd9d73b893cf23b5342efe184d25c65e9f"},
		{"hash above order", allOnes, "5cbdf0646e5db4eaa398f365f2ea7a0e3d419b7e0330e39ce92bddedcac4f9bc", "84c16df25756d293fef21f7dd00ffd254056377b6c4fa6d829f6228f92764d61", 0, "044bd98645ccda2a528ae5641e6a91e9b1aef6d90530e65a4df5e8af7bdde1658314785a1903e309eed253a232ab535f4d828c39de18019a658cfd0b14fdbe59b7"},
		{"x above order is not on the curve", testHash, "1", testHash, 2, ""},
		{"x above field", testHash, r0, s0, 2, ""},
		{"unknown recovery id", testHash, r0, s0, 4, ""},
		{"zero r", testHash, "0", s0, 0, ""},
		{"zero s", testHash, r0, "0", 0, ""},
		{"r equal to order", testHash, n, s0, 0, ""},
		{"s equal to order", testHash, r0, n, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := new(big.Int).SetString(tc.r, 16)
			s, _ := new(big.Int).SetString(tc.s, 16)

			got, ok := RecoverUncompressed(mustHex(t, tc.hash), r, s, tc.v)
			if ok != (tc.want != "") || !bytes.Equal(got, mustHex(t, tc.want)) {
				t.Fatalf("recovered %x (%v), want %s", got, ok, tc.want)
			}
		})
	}
}

func TestRecoverUncompressedRejectsInfinity(t *testing.T) {
	// With R = k*G and e = s*k the recovered key is r^-1 * (s*R - e*G) = 0.
	k := new(secp256k1.ModNScalar).SetInt(9)
	s := new(secp256k1.ModNScalar).SetInt(12345)
	hash := new(secp256k1.ModNScalar).Mul2(k, s).Bytes()

	r := new(big.Int).SetBytes(mustHex(t, testX))
	if got, ok := RecoverUncompressed(hash[:], r, big.NewInt(12345), 1); ok || got != nil {
		t.Fatalf("recovered %x, want failure at infinity", got)
	}
}

func TestXOnlyPubkeyTweakAddUncompressedVectors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		key, tweak []byte
		want       string
	}{
		{"zero tweak", mustHex(t, testX), make([]byte, 32), "04" + testX + "33cc76de4f5826029bc7f68e89c49e165227775bc8a071f0fa33d9d439b05ff8"},
		{"tweak", mustHex(t, testX), mustHex(t, testHash), "04f310f5394343b8d0e09d560054b222ea98923901183852bd46d317fe3cd6b6051210073caaa99372f448303b8252281ed8075c388d647b244b3867029657a36b"},
		// The even-y point with this x is -9*G.
		{"result at infinity", mustHex(t, testX), bytes32(big.NewInt(9)), ""},
		{"tweak equal to order", mustHex(t, testX), bytes32(curveN), ""},
		{"key equal to field prime", bytes32(curveP), make([]byte, 32), ""},
		{"key not on the curve", make([]byte, 32), make([]byte, 32), ""},
		{"short key", []byte{1}, make([]byte, 32), ""},
		{"short tweak", mustHex(t, testX), []byte{1}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := XOnlyPubkeyTweakAddUncompressed(tc.key, tc.tweak)
			if ok != (tc.want != "") || !bytes.Equal(got, mustHex(t, tc.want)) {
				t.Fatalf("tweaked key %x (%v), want %s", got, ok, tc.want)
			}
		})
	}
}

func TestRecoverUncompressedAllocations(t *testing.T) {
	hash := mustHex(t, testHash)
	r := big.NewInt(2)
	s := new(big.Int).SetBytes(hash)

	// Affine big.Int point arithmetic needs thousands of allocations per call.
	if got := testing.AllocsPerRun(10, func() {
		if _, ok := RecoverUncompressed(hash, r, s, 2); !ok {
			t.Fatal("recovery failed")
		}
	}); got > 16 {
		t.Fatalf("recovery made %.0f allocations, want at most 16", got)
	}
}
