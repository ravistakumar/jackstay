package workflow

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// USD is an amount of US dollars, counted in whole cents so that it is exact.
// A workflow's amounts are greater than zero and at most [MaxUSD].
//
// In JSON it is a number with at most two decimal places, written as short
// as it can be: 500 cents is 5, 50 cents is 0.5.
type USD int64

// MaxUSD is the largest budget a workflow may set: 10000 dollars.
const MaxUSD USD = 10000 * 100

// usdPattern is how an amount is written: digits, then at most two decimal
// places. No sign, no exponent.
var usdPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,2})?$`)

var errUSD = errors.New("must be greater than 0 and at most 10000, with at most two decimal places")

// parseUSD reads an amount as a workflow writes it, such as 5 or 0.50.
func parseUSD(s string) (USD, error) {
	if !usdPattern.MatchString(s) {
		return 0, errUSD
	}
	whole, frac, _ := strings.Cut(s, ".")
	dollars, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || dollars > int64(MaxUSD/100) {
		return 0, errUSD
	}
	cents := int64(0)
	if frac != "" {
		cents, _ = strconv.ParseInt((frac + "0")[:2], 10, 64)
	}
	u := USD(dollars*100 + cents)
	if u <= 0 || u > MaxUSD {
		return 0, errUSD
	}
	return u, nil
}

// String returns the amount as JSON writes it, such as "5" or "0.05".
func (u USD) String() string {
	sign, v := "", int64(u)
	if v < 0 {
		sign, v = "-", -v
	}
	d, c := v/100, v%100
	switch {
	case c == 0:
		return fmt.Sprintf("%s%d", sign, d)
	case c%10 == 0:
		return fmt.Sprintf("%s%d.%d", sign, d, c/10)
	}
	return fmt.Sprintf("%s%d.%02d", sign, d, c)
}

// MarshalJSON writes the amount as a JSON number. An amount a workflow may
// not hold is an error.
func (u USD) MarshalJSON() ([]byte, error) {
	if u <= 0 || u > MaxUSD {
		return nil, fmt.Errorf("workflow: budget of %d cents: %w", int64(u), errUSD)
	}
	return []byte(u.String()), nil
}

// UnmarshalJSON reads a JSON number written as [USD.MarshalJSON] writes it,
// or any other with at most two decimal places. null leaves u alone.
func (u *USD) UnmarshalJSON(b []byte) error {
	if bytes.Equal(b, []byte("null")) {
		return nil
	}
	v, err := parseUSD(string(b))
	if err != nil {
		return fmt.Errorf("workflow: budget %s: %w", b, err)
	}
	*u = v
	return nil
}
