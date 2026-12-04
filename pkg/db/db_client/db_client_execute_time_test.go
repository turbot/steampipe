package db_client

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/turbot/pipe-fittings/v2/queryresult"
)

// A time shows as psql shows it: HH:MM:SS, then the fractional seconds with trailing zeros removed, and 24 kept as an hour.
// Each case is the value pgx returns for the literal, and the text Postgres 14.24 wrote for it (select '<literal>'::time::text).
// Reference: https://github.com/turbot/steampipe/issues/5262
func TestPopulateRow_TimeShowsAsPostgresWritesIt(t *testing.T) {
	tests := []struct {
		literal      string
		microseconds int64
		want         string
	}{
		{"00:00:00", 0, "00:00:00"},
		{"15:30:45", 55845000000, "15:30:45"},
		{"12:00:00.5", 43200500000, "12:00:00.5"},
		{"23:59:59.999999", 86399999999, "23:59:59.999999"},
		{"00:00:00.000001", 1, "00:00:00.000001"},
		{"00:00:00.1", 100000, "00:00:00.1"},
		{"10:20:30.120000", 37230120000, "10:20:30.12"},
		{"24:00:00", 86400000000, "24:00:00"},
	}
	for _, tt := range tests {
		t.Run(tt.literal, func(t *testing.T) {
			row, err := populateRow([]interface{}{pgtype.Time{Microseconds: tt.microseconds, Valid: true}}, []*queryresult.ColumnDef{{Name: "t", DataType: "TIME"}})
			if err != nil {
				t.Fatal(err)
			}
			if row[0] != tt.want {
				t.Errorf("time '%s' shows as %q, want %q", tt.literal, row[0], tt.want)
			}
		})
	}
}

// A NULL time stays NULL: pgx returns nil for it, and it is not formatted as 00:00:00
func TestPopulateRow_NullTimeStaysNull(t *testing.T) {
	row, err := populateRow([]interface{}{nil}, []*queryresult.ColumnDef{{Name: "t", DataType: "TIME"}})
	if err != nil {
		t.Fatal(err)
	}
	if row[0] != nil {
		t.Errorf("a NULL time shows as %q, want nil", row[0])
	}
}
