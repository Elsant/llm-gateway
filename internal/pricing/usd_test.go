package pricing

import "testing"

func TestParseUSD(t *testing.T) {
	ok := map[string]int64{
		"25": 25_000_000, "25.5": 25_500_000, "$0.000001": 1, "0": 0,
		".5": 500_000, "7.": 7_000_000, "\t1.25\n": 1_250_000, "0.1": 100_000,
	}
	for in, want := range ok {
		if got, err := ParseUSD(in); err != nil || got != want {
			t.Errorf("ParseUSD(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "$", ".", "-1", "+1", "1.0000001", "abc", "1,5", "1e3", "2000000000", "1.-5"} {
		if got, err := ParseUSD(in); err == nil {
			t.Errorf("ParseUSD(%q) = %d, want an error", in, got)
		}
	}
}

func TestFormatUSD(t *testing.T) {
	for micro, want := range map[int64]string{0: "$0.000000", 1: "$0.000001", 25_500_000: "$25.500000", -1_500_000: "-$1.500000"} {
		if got := FormatUSD(micro); got != want {
			t.Errorf("FormatUSD(%d) = %q, want %q", micro, got, want)
		}
	}
}

func FuzzParseUSD(f *testing.F) {
	for _, s := range []string{"25", "0.000001", "$1.5", "-1", "1e9"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		micro, err := ParseUSD(s)
		if err != nil {
			return
		}
		if micro < 0 {
			t.Fatalf("ParseUSD(%q) = %d: negative", s, micro)
		}
		// Round trip: what FormatUSD prints parses back to the same amount.
		if back, err := ParseUSD(FormatUSD(micro)); err != nil || back != micro {
			t.Fatalf("round trip of %q: %d -> %q -> %d, %v", s, micro, FormatUSD(micro), back, err)
		}
	})
}
