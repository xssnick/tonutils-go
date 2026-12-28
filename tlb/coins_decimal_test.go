package tlb

import (
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestCoinsDecimalBoundaries(t *testing.T) {
	const maxAmount = "1329227995784915872903807060280344575" // 2^120 - 1
	small := "0." + strings.Repeat("0", 126) + "1"
	for _, tc := range []struct {
		value    string
		decimals int
		nano     string
		text     string
	}{
		{"-0.00001", 4, "0", "0"},
		{"-0.01239", 4, "-123", "-0.0123"},
		{"+00123.4500", 9, "123450000000", "123.45"},
		{"1000", 0, "1000", "1000"},
		{"18446744073709551616", 0, "18446744073709551616", "18446744073709551616"},
		{"-" + maxAmount, 0, "-" + maxAmount, "-" + maxAmount},
		{strings.Repeat("0", 1000) + maxAmount, 0, maxAmount, maxAmount},
		{small, 127, "1", small},
	} {
		got, err := FromDecimal(tc.value, tc.decimals)
		if err != nil || got.Decimals() != tc.decimals || got.Nano().String() != tc.nano || got.String() != tc.text {
			t.Fatalf("FromDecimal(%q, %d) = %s (%s), %v", tc.value, tc.decimals, got, got.Nano(), err)
		}
	}

	for _, value := range []string{"", "++1", "-.1", "1.", "1.234x", "1.237.0", "13292279957849158729038070602803445.76", strings.Repeat("9", 38)} {
		if _, err := FromDecimal(value, 2); err == nil {
			t.Errorf("accepted invalid amount %q", value)
		}
	}
	if _, err := FromDecimal("1.0", 0); err == nil {
		t.Fatal("accepted a decimal point for integer precision")
	}
}

func TestNanoDecimalJSON(t *testing.T) {
	for _, s := range []string{"0", "012", "+42", "-9223372036854775808", "18446744073709551615", "18446744073709551616", "-" + strings.Repeat("9", 80)} {
		want, _ := new(big.Int).SetString(s, 10)
		var got Coins
		if err := got.UnmarshalJSON([]byte(strconv.Quote(s))); err != nil {
			t.Fatal(err)
		}
		encoded, err := got.MarshalJSON()
		if err != nil || string(encoded) != strconv.Quote(want.String()) || got.Decimals() != 9 {
			t.Fatalf("nano amount %q: %s, %v", s, encoded, err)
		}
	}
}

// Structs holding amounts are compared with reflect.DeepEqual, so a zero must
// have one representation whichever way it was made.
func TestZeroCoinsRepresentation(t *testing.T) {
	var loaded Coins
	if err := loaded.LoadFromCell(cell.BeginCell().MustStoreCoins(0).ToSlice()); err != nil {
		t.Fatal(err)
	}

	var decoded Coins
	if err := decoded.UnmarshalJSON([]byte(`"0"`)); err != nil {
		t.Fatal(err)
	}
	for name, zero := range map[string]Coins{
		"ZeroCoins":    ZeroCoins,
		"FromNanoTONU": FromNanoTONU(0),
		"FromTON":      MustFromTON("-0.00"),
		"FromNanoTON":  FromNanoTON(new(big.Int)),
		"JSON":         decoded,
	} {
		if !reflect.DeepEqual(zero, loaded) {
			t.Errorf("%s differs from a loaded zero", name)
		}
	}

	// Nano returns a copy, so the shared zero can't be changed through it.
	FromNanoTONU(0).Nano().SetInt64(5)
	if ZeroCoins.Nano().Sign() != 0 || loaded.Nano().Sign() != 0 {
		t.Fatal("shared zero was modified")
	}
}
