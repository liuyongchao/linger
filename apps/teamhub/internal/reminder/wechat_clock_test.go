package reminder

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

func TestWeChatClockPlan(t *testing.T) {
	for _, tc := range []struct {
		name, zone, now, operation, clock, want, daily string
	}{
		{"earlier today", "Asia/Shanghai", "2026-12-16T01:00:00Z", "today_at", "10:10", "2026-12-16T02:10:00Z", "15:00"},
		{"later today", "Asia/Shanghai", "2026-12-16T08:00:00Z", "today_at", "20:00", "2026-12-16T12:00:00Z", "15:00"},
		{"next local day", "Asia/Shanghai", "2026-12-31T16:05:00Z", "skip_today", "", "2027-01-02T07:00:00Z", "15:00"},
		{"after regular slot", "Asia/Shanghai", "2026-12-16T09:00:00Z", "skip_today", "", "2026-12-17T07:00:00Z", "15:00"},
		{"spring gap", "America/New_York", "2026-03-07T15:00:00Z", "skip_today", "", "2026-03-08T19:00:00Z", "15:00"},
		{"fall fold", "America/New_York", "2026-10-31T14:00:00Z", "skip_today", "", "2026-11-01T20:00:00Z", "15:00"},
		{"permanent", "Asia/Shanghai", "2026-12-16T06:00:00Z", "daily_at", "20:30", "2026-12-16T12:30:00Z", "20:30"},
		{"permanent past", "Asia/Shanghai", "2026-12-16T06:00:00Z", "daily_at", "08:30", "2026-12-17T00:30:00Z", "08:30"},
		{"missing time", "America/New_York", "2026-03-08T05:00:00Z", "today_at", "02:30", "", ""},
		{"past", "Asia/Shanghai", "2026-12-16T01:00:00Z", "today_at", "08:59", "", ""},
		{"exact time", "UTC", "2026-12-16T01:00:00Z", "today_at", "01:00", "", ""},
		{"invalid clock", "UTC", "2026-12-16T01:00:00Z", "daily_at", "24:00", "", ""},
		{"unexpected clock", "UTC", "2026-12-16T01:00:00Z", "skip_today", "08:00", "", ""},
		{"unknown", "UTC", "2026-12-16T01:00:00Z", "unknown", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			daily, err := ParseSchedule(Schedule{Kind: "daily", Time: "15:00", Timezone: tc.zone})
			if err != nil {
				t.Fatal(err)
			}
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			got, next, err := planWeChatClock(daily, tc.operation, tc.clock, now)
			if tc.want == "" {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("wanted invalid clock, got %v with error %v", next, err)
				}
				return
			}
			if err != nil || next.Format(time.RFC3339) != tc.want || ScheduleFromCadence(got).Time != tc.daily || got.Timezone != tc.zone {
				t.Fatalf("next=%v cadence=%+v error=%v, want %s daily %s", next, ScheduleFromCadence(got), err, tc.want, tc.daily)
			}
		})
	}
}

type weChatClockLookup struct {
	store.DBTX
	flexible bool
	err      error
}

func (lookup weChatClockLookup) QueryRow(context.Context, string, ...any) pgx.Row { return lookup }

func (lookup weChatClockLookup) Scan(dest ...any) error {
	*dest[0].(*bool) = lookup.flexible
	return lookup.err
}

func TestWeChatClockResumesTomorrow(t *testing.T) {
	daily, err := ParseSchedule(Schedule{Kind: "daily", Time: "15:00", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatal(err)
	}
	agent := "agent"
	record := store.RoomReminder{CadenceKind: optionalText(&daily.Kind), Hour: optionalInt4(daily.Hour), Minute: optionalInt4(daily.Minute), Timezone: daily.Timezone, MentionActorID: optionalText(&agent)}
	early := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	regular := early.Add(5 * time.Hour)
	late := regular.Add(4 * time.Hour)
	tomorrow := regular.AddDate(0, 0, 1)
	for _, tc := range []struct {
		name           string
		due, now, want time.Time
		lookup         *store.Queries
	}{
		{"one day replacement", early, early, tomorrow, store.New(weChatClockLookup{flexible: true})},
		{"ordinary schedule", early, early, regular, store.New(weChatClockLookup{})},
		{"on time", regular, regular, tomorrow, nil},
		{"later than usual", late, late, tomorrow, nil},
		{"overdue", early, late, tomorrow, nil},
		{"next day's slot still ahead", early, tomorrow.Add(-time.Hour), tomorrow, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next, err := nextReminderOccurrence(t.Context(), tc.lookup, record, tc.due, tc.now)
			if err != nil || !next.Equal(tc.want) {
				t.Fatalf("next=%v err=%v, want %v", next, err, tc.want)
			}
		})
	}
	if _, err := nextReminderOccurrence(t.Context(), store.New(weChatClockLookup{err: context.Canceled}), record, early, early); !errors.Is(err, context.Canceled) {
		t.Fatalf("lookup failed: %v", err)
	}
}
