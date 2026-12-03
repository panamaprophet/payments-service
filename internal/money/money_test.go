package money

import (
	"errors"
	"testing"
)

func TestParseCents(t *testing.T) {
	accepted := map[string]int64{
		"300":     30000,
		"5800.5":  580050,
		"1200.75": 120075,
		"0.01":    1,
		"0":       0,
		"1.00":    100,
		"0050":    5000,
	}

	for in, want := range accepted {
		got, err := ParseCents(in)
		if err != nil || got != want {
			t.Errorf("ParseCents(%q) = %d, %v; want %d", in, got, err, want)
		}
	}

	rejected := []string{
		"", ".5", "1.", "1.234", "-1", "+1", "1e3", " 1", "1 ", "1,000",
		"1.2.3", "abc", "１", "92233720368547758.08", "9999999999999999999999999",
	}

	for _, in := range rejected {
		if got, err := ParseCents(in); !errors.Is(err, ErrInvalidAmount) {
			t.Errorf("ParseCents(%q) = %d, %v; want ErrInvalidAmount", in, got, err)
		}
	}
}
