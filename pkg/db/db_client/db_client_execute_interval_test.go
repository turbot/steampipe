package db_client

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/turbot/pipe-fittings/v2/queryresult"
)

// An interval shows as psql shows it: as Postgres writes it with its default IntervalStyle, postgres.
// Each case is the value pgx returns for the literal, and the text Postgres 14.24 wrote for it (select '<literal>'::interval::text).
// Reference: https://github.com/turbot/steampipe/issues/5234
func TestPopulateRow_IntervalShowsAsPostgresWritesIt(t *testing.T) {
	tests := []struct {
		literal  string
		interval pgtype.Interval
		want     string
	}{
		{"0", pgtype.Interval{Months: 0, Days: 0, Microseconds: 0, Valid: true}, "00:00:00"},
		{"25:00:00", pgtype.Interval{Months: 0, Days: 0, Microseconds: 90000000000, Valid: true}, "25:00:00"},
		{"-01:00:00", pgtype.Interval{Months: 0, Days: 0, Microseconds: -3600000000, Valid: true}, "-01:00:00"},
		{"00:00:00.5", pgtype.Interval{Months: 0, Days: 0, Microseconds: 500000, Valid: true}, "00:00:00.5"},
		{"00:00:00.123456", pgtype.Interval{Months: 0, Days: 0, Microseconds: 123456, Valid: true}, "00:00:00.123456"},
		{"00:00:00.000001", pgtype.Interval{Months: 0, Days: 0, Microseconds: 1, Valid: true}, "00:00:00.000001"},
		{"-00:00:00.25", pgtype.Interval{Months: 0, Days: 0, Microseconds: -250000, Valid: true}, "-00:00:00.25"},
		{"1 year 2 months 3 days", pgtype.Interval{Months: 14, Days: 3, Microseconds: 0, Valid: true}, "1 year 2 mons 3 days"},
		{"1 year 2 months 3 days 04:05:06", pgtype.Interval{Months: 14, Days: 3, Microseconds: 14706000000, Valid: true}, "1 year 2 mons 3 days 04:05:06"},
		{"1 day", pgtype.Interval{Months: 0, Days: 1, Microseconds: 0, Valid: true}, "1 day"},
		{"2 days", pgtype.Interval{Months: 0, Days: 2, Microseconds: 0, Valid: true}, "2 days"},
		{"-1 day", pgtype.Interval{Months: 0, Days: -1, Microseconds: 0, Valid: true}, "-1 days"},
		{"1 month", pgtype.Interval{Months: 1, Days: 0, Microseconds: 0, Valid: true}, "1 mon"},
		{"-1 month", pgtype.Interval{Months: -1, Days: 0, Microseconds: 0, Valid: true}, "-1 mons"},
		{"12 months", pgtype.Interval{Months: 12, Days: 0, Microseconds: 0, Valid: true}, "1 year"},
		{"-14 months", pgtype.Interval{Months: -14, Days: 0, Microseconds: 0, Valid: true}, "-1 years -2 mons"},
		{"1 day -01:00:00", pgtype.Interval{Months: 0, Days: 1, Microseconds: -3600000000, Valid: true}, "1 day -01:00:00"},
		{"-1 day +01:00:00", pgtype.Interval{Months: 0, Days: -1, Microseconds: 3600000000, Valid: true}, "-1 days +01:00:00"},
		{"-1 year -2 months -3 days -04:05:06.5", pgtype.Interval{Months: -14, Days: -3, Microseconds: -14706500000, Valid: true}, "-1 years -2 mons -3 days -04:05:06.5"},
		{"-1 year +2 days", pgtype.Interval{Months: -12, Days: 2, Microseconds: 0, Valid: true}, "-1 years +2 days"},
		{"3 days 100:00:00", pgtype.Interval{Months: 0, Days: 3, Microseconds: 360000000000, Valid: true}, "3 days 100:00:00"},
		{"1 mon -1 day", pgtype.Interval{Months: 1, Days: -1, Microseconds: 0, Valid: true}, "1 mon -1 days"},
		{"00:01:00", pgtype.Interval{Months: 0, Days: 0, Microseconds: 60000000, Valid: true}, "00:01:00"},
		{"00:00:59", pgtype.Interval{Months: 0, Days: 0, Microseconds: 59000000, Valid: true}, "00:00:59"},
		{"838:59:59.999999", pgtype.Interval{Months: 0, Days: 0, Microseconds: 3020399999999, Valid: true}, "838:59:59.999999"},
		{"1 year 00:00:00.1", pgtype.Interval{Months: 12, Days: 0, Microseconds: 100000, Valid: true}, "1 year 00:00:00.1"},
	}
	for _, tt := range tests {
		t.Run(tt.literal, func(t *testing.T) {
			row, err := populateRow([]interface{}{tt.interval}, []*queryresult.ColumnDef{{Name: "i", DataType: "INTERVAL"}})
			if err != nil {
				t.Fatal(err)
			}
			if row[0] != tt.want {
				t.Errorf("interval '%s' shows as %q, want %q", tt.literal, row[0], tt.want)
			}
		})
	}
}

// A NULL interval stays NULL: pgx returns nil for it, and it is not formatted as 00:00:00
func TestPopulateRow_NullIntervalStaysNull(t *testing.T) {
	row, err := populateRow([]interface{}{nil}, []*queryresult.ColumnDef{{Name: "i", DataType: "INTERVAL"}})
	if err != nil {
		t.Fatal(err)
	}
	if row[0] != nil {
		t.Errorf("a NULL interval shows as %q, want nil", row[0])
	}
}
