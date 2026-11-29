package chore

import (
	"strings"
	"testing"
	"time"
)

func TestParseDurationCompatibility(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  time.Duration
	}{
		{"0d", 0}, {"-0d", 0}, {"+1d", 24 * time.Hour},
		{"1d", 24 * time.Hour}, {"-1d", -24 * time.Hour},
		{"1.5d", 36 * time.Hour}, {"-1.5d", -36 * time.Hour},
		{"106751d", 106751 * 24 * time.Hour}, {"-106751d", -106751 * 24 * time.Hour},
		// Compound spellings pin the existing hour-parse-then-scale precision.
		{"384307168202282325ns0d", 9223372036854775800},
		{"-384307168202282325ns0d", -9223372036854775800},
		{"106751.991167300646d", 9223372036854775800},
		{"-106751.991167300646d", -9223372036854775800},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := ParseDuration(tc.input)
			if err != nil || got != tc.want {
				t.Fatalf("ParseDuration(%q) = %v, %v; want %v", tc.input, got, err, tc.want)
			}
		})
	}
	// Non-day inputs and unsuccessful intermediate parses keep stdlib behavior.
	for _, input := range []string{"24h", "-1.5h", "9223372036854775807ns", "-9223372036854775808ns", "banana", "d", "1xd", "999999999999999999999d"} {
		t.Run(input, func(t *testing.T) {
			intermediate := input
			if before, ok := strings.CutSuffix(input, "d"); ok {
				intermediate = before + "h"
			}
			want, wantErr := time.ParseDuration(intermediate)
			got, err := ParseDuration(input)
			if got != want || (err == nil) != (wantErr == nil) || (err != nil && err.Error() != wantErr.Error()) {
				t.Fatalf("ParseDuration(%q) = %v, %v; want %v, %v", input, got, err, want, wantErr)
			}
		})
	}
}

func TestParseDurationRejectsDayOverflow(t *testing.T) {
	for _, input := range []string{
		"106752d", "-106752d", "200000d", "-200000d", "300000d", "-300000d",
		"384307168202282326ns0d", "-384307168202282326ns0d",
		"106751.991167300647d", "-106751.991167300647d",
	} {
		t.Run(input, func(t *testing.T) {
			got, err := ParseDuration(input)
			want := "duration \"" + input + "\" overflows time.Duration"
			if got != 0 || err == nil || err.Error() != want {
				t.Fatalf("ParseDuration(%q) = %v, %v; want zero and %q", input, got, err, want)
			}
		})
	}
}
