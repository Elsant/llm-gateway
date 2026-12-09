package pricing

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// FormatUSD prints micro-USD as dollars with 6 decimals ("$1.250000"):
// exact, no float.
func FormatUSD(micro int64) string {
	sign := ""
	if micro < 0 {
		sign, micro = "-", -micro
	}
	return fmt.Sprintf("%s$%d.%06d", sign, micro/1_000_000, micro%1_000_000)
}

// maxUSD keeps ParseUSD's result far inside int64 (about $9.2 trillion).
const maxUSD = 1_000_000_000

// ParseUSD reads a non-negative dollar amount ("25", "25.5", "$0.000001")
// as micro-USD. Parsed as decimal text, not through float64: 0.1 has no
// exact binary form, and money must not drift by a micro-dollar.
func ParseUSD(s string) (int64, error) {
	t := strings.TrimPrefix(strings.TrimSpace(s), "$")
	whole, frac, _ := strings.Cut(t, ".")
	switch {
	case whole == "" && frac == "":
		return 0, errors.New("empty amount")
	case len(frac) > 6:
		return 0, fmt.Errorf("%q: at most 6 decimals (one micro-dollar)", s)
	case strings.ContainsAny(whole+frac, "+-"):
		return 0, fmt.Errorf("%q: must be a plain non-negative number", s)
	}
	var w, f int64
	var err error
	if whole != "" {
		if w, err = strconv.ParseInt(whole, 10, 64); err != nil || w > maxUSD {
			return 0, fmt.Errorf("%q: not a dollar amount up to %d", s, maxUSD)
		}
	}
	if frac != "" {
		if f, err = strconv.ParseInt(frac+strings.Repeat("0", 6-len(frac)), 10, 64); err != nil {
			return 0, fmt.Errorf("%q: not a dollar amount", s)
		}
	}
	return w*1_000_000 + f, nil
}
