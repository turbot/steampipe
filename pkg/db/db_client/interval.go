package db_client

import (
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	microsecondsPerSecond = int64(1_000_000)
	microsecondsPerMinute = 60 * microsecondsPerSecond
	microsecondsPerHour   = 60 * microsecondsPerMinute
)

// formatInterval writes an interval as Postgres does with its default IntervalStyle, postgres, so it shows as psql
// shows it: "1 year 2 mons 3 days 04:05:06.5", "25:00:00", "-1 days +01:00:00". It follows EncodeInterval in Postgres's
// src/backend/utils/adt/datetime.c.
func formatInterval(interval pgtype.Interval) string {
	var sb strings.Builder
	isZero := true
	// a part after a negative part shows its sign, even when it is positive
	isBefore := false

	parts := []struct {
		value int64
		unit  string
	}{
		{int64(interval.Months / 12), "year"},
		{int64(interval.Months % 12), "mon"},
		{int64(interval.Days), "day"},
	}
	for _, part := range parts {
		if part.value == 0 {
			continue
		}
		if !isZero {
			sb.WriteString(" ")
		}
		if isBefore && part.value > 0 {
			sb.WriteString("+")
		}
		sb.WriteString(fmt.Sprintf("%d %s", part.value, part.unit))
		if part.value != 1 {
			sb.WriteString("s")
		}
		isBefore = part.value < 0
		isZero = false
	}

	// the time part shows when it is not zero, and when nothing else does: an interval of zero is 00:00:00
	if !isZero && interval.Microseconds == 0 {
		return sb.String()
	}
	if !isZero {
		sb.WriteString(" ")
	}
	microseconds := interval.Microseconds
	if microseconds < 0 {
		sb.WriteString("-")
		microseconds = -microseconds
	} else if isBefore {
		sb.WriteString("+")
	}
	sb.WriteString(formatTimeOfDay(microseconds))
	return sb.String()
}

// formatTimeOfDay writes a count of microseconds as Postgres writes the time part of an interval and a time of day:
// HH:MM:SS, then the fractional seconds with trailing zeros removed. The hour is not wrapped, so a time of
// 24:00:00, which Postgres allows, stays 24:00:00. The count is not negative: the caller writes the sign.
func formatTimeOfDay(microseconds int64) string {
	text := fmt.Sprintf("%02d:%02d:%02d",
		microseconds/microsecondsPerHour,
		microseconds%microsecondsPerHour/microsecondsPerMinute,
		microseconds%microsecondsPerMinute/microsecondsPerSecond)
	if fraction := microseconds % microsecondsPerSecond; fraction != 0 {
		text += strings.TrimRight(fmt.Sprintf(".%06d", fraction), "0")
	}
	return text
}
