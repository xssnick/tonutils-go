package tlb

import (
	"encoding/json"
	"testing"

	"github.com/xssnick/tonutils-go/address"
)

func BenchmarkPayment(b *testing.B) {
	amounts := []string{"42.08", "0.000000001", "250000", "-0.123456789"}
	b.Run("FromTON", func(b *testing.B) {
		i := 0
		for b.Loop() {
			MustFromTON(amounts[i])
			i = (i + 1) % len(amounts)
		}
	})

	b.Run("FromTONAndJSON", func(b *testing.B) {
		var payment struct {
			Recipient *address.Address
			Amount    Coins
		}
		payment.Recipient = address.NewAddress(0, 0, make([]byte, 32))
		i := 0
		for b.Loop() {
			payment.Amount = MustFromTON(amounts[i])
			if _, err := json.Marshal(payment); err != nil {
				b.Fatal(err)
			}
			i = (i + 1) % len(amounts)
		}
	})
}
