package discoverystore

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	discovery "github.com/open-rails/contentkit/discovery"
)

func TestZoneCanonicalizesIANABackwardAliases(t *testing.T) {
	t.Run("common legacy aliases map to canonical names", func(t *testing.T) {
		cases := []struct {
			input string
			want  string
		}{
			{"Asia/Calcutta", "Asia/Kolkata"},
			{"Asia/Katmandu", "Asia/Kathmandu"},
			{"Asia/Saigon", "Asia/Ho_Chi_Minh"},
			{"Europe/Kiev", "Europe/Kyiv"},
			{"US/Eastern", "America/New_York"},
			{"US/Pacific", "America/Los_Angeles"},
			{"Japan", "Asia/Tokyo"},
			{"CET", "Europe/Brussels"},
			{"UTC", "UTC"},
			{"Asia/Kolkata", "Asia/Kolkata"},
		}
		for _, tc := range cases {
			loc, err := zone(tc.input)
			if err != nil {
				t.Fatalf("zone(%q) returned error: %v", tc.input, err)
			}
			if loc.String() != tc.want {
				t.Errorf("zone(%q) = %q, want %q", tc.input, loc.String(), tc.want)
			}
		}
	})

	t.Run("every backward alias target loads cleanly and is canonical", func(t *testing.T) {
		if len(ianaBackwardZones) < 200 {
			t.Fatalf("expected full IANA backward link table, got %d entries", len(ianaBackwardZones))
		}
		if _, remapped := ianaBackwardZones["UTC"]; remapped {
			t.Fatal("UTC must not be remapped in ianaBackwardZones")
		}
		for alias, target := range ianaBackwardZones {
			if alias == target {
				t.Errorf("self-mapping in ianaBackwardZones: %q", alias)
			}
			if chained, isChained := ianaBackwardZones[target]; isChained {
				t.Errorf("chained mapping: %q -> %q -> %q", alias, target, chained)
			}
			targetLoc, err := time.LoadLocation(target)
			if err != nil {
				t.Errorf("time.LoadLocation(%q) (target of %q) failed: %v", target, alias, err)
				continue
			}
			if targetLoc.String() != target {
				t.Errorf("time.LoadLocation(%q).String() = %q", target, targetLoc.String())
			}
			loc, err := zone(alias)
			if err != nil {
				t.Errorf("zone(%q) failed: %v", alias, err)
				continue
			}
			if loc.String() != target {
				t.Errorf("zone(%q) = %q, want %q", alias, loc.String(), target)
			}
		}
	})

	t.Run("rejects Local and invalid zones", func(t *testing.T) {
		for _, bad := range []string{"Local", "Mars/Olympus_Mons", "Asia/Not_A_City"} {
			if loc, err := zone(bad); err == nil {
				t.Errorf("zone(%q) = %q, want error", bad, loc)
			}
		}
	})
}

func TestIsInvalidParameterValue(t *testing.T) {
	tzErr := &pgconn.PgError{Code: "22023", Message: `time zone "Asia/Calcutta" not recognized`}
	if !isInvalidParameterValue(tzErr) {
		t.Fatal("expected SQLSTATE 22023 to match")
	}
	if !isInvalidParameterValue(fmt.Errorf("wrapped: %w", tzErr)) {
		t.Fatal("expected wrapped SQLSTATE 22023 to match")
	}
	for _, err := range []error{
		nil,
		errors.New("plain error"),
		&pgconn.PgError{Code: "57014", Message: "statement timeout"},
		&pgconn.PgError{Code: "42601", Message: "syntax error"},
	} {
		if isInvalidParameterValue(err) {
			t.Errorf("isInvalidParameterValue(%v) = true, want false", err)
		}
	}
}

func TestReleaseDateGoBucketing(t *testing.T) {
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	kathmandu, err := time.LoadLocation("Asia/Kathmandu")
	if err != nil {
		t.Fatal(err)
	}

	// 2026-01-01T18:20:00Z is 2026-01-01 23:50 in Asia/Kolkata (+05:30)
	// and 2026-01-02 00:05 in Asia/Kathmandu (+05:45).
	tBoundary := time.Date(2026, 1, 1, 18, 20, 0, 0, time.UTC)
	tLater := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

	kolCounts := map[string]discovery.DateCount{}
	addReleaseDate(kolCounts, tBoundary, true, kolkata, time.DateOnly, "")
	addReleaseDate(kolCounts, tLater, false, kolkata, time.DateOnly, "")
	gotKol := sortReleaseDates(kolCounts)
	wantKol := []discovery.DateCount{
		{Date: "2026-01-02", Count: 1, Free: 0},
		{Date: "2026-01-01", Count: 1, Free: 1},
	}
	if !reflect.DeepEqual(gotKol, wantKol) {
		t.Fatalf("Kolkata buckets = %+v, want %+v", gotKol, wantKol)
	}

	ktmCounts := map[string]discovery.DateCount{}
	addReleaseDate(ktmCounts, tBoundary, true, kathmandu, time.DateOnly, "")
	addReleaseDate(ktmCounts, tLater, false, kathmandu, time.DateOnly, "")
	gotKtm := sortReleaseDates(ktmCounts)
	wantKtm := []discovery.DateCount{
		{Date: "2026-01-02", Count: 2, Free: 1},
	}
	if !reflect.DeepEqual(gotKtm, wantKtm) {
		t.Fatalf("Kathmandu buckets = %+v, want %+v", gotKtm, wantKtm)
	}

	// Cursor filtering drops buckets >= before.
	paged := map[string]discovery.DateCount{}
	addReleaseDate(paged, tBoundary, true, kolkata, time.DateOnly, "2026-01-02")
	addReleaseDate(paged, tLater, false, kolkata, time.DateOnly, "2026-01-02")
	gotPaged := sortReleaseDates(paged)
	wantPaged := []discovery.DateCount{{Date: "2026-01-01", Count: 1, Free: 1}}
	if !reflect.DeepEqual(gotPaged, wantPaged) {
		t.Fatalf("cursor-filtered buckets = %+v, want %+v", gotPaged, wantPaged)
	}
}
