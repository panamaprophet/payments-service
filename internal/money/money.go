package money

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

var ErrInvalidAmount = errors.New("invalid amount")

var amountPattern = regexp.MustCompile(`^\d+(\.\d{1,2})?$`)

func ParseCents(s string) (int64, error) {
	if !amountPattern.MatchString(s) {
		return 0, ErrInvalidAmount
	}

	whole, frac, _ := strings.Cut(s, ".")

	cents, err := strconv.ParseInt(whole+frac+"00"[len(frac):], 10, 64)
	if err != nil {
		return 0, ErrInvalidAmount
	}

	return cents, nil
}
