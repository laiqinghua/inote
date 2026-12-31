package backup

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"
)

// Retention holds the daily/weekly/monthly retention counts.
type Retention struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
}

type managedObject struct {
	Key  string
	Time time.Time
}

// listManagedObjects lists all objects under <prefix>backups/, following
// continuation tokens until exhausted, and returns only keys matching the
// managed backup naming pattern.
func (m *Manager) listManagedObjects(ctx context.Context) ([]managedObject, error) {
	if m.s3 == nil {
		return nil, errors.New("s3 client is not configured")
	}
	prefix := normalizePrefix(m.cfg.Prefix) + backupsSubdir
	var out []managedObject
	token := ""
	for pages := 0; ; pages++ {
		if pages > 100000 {
			return nil, errors.New("too many listing pages")
		}
		page, err := m.s3.ListObjectsV2(ctx, prefix, token)
		if err != nil {
			return nil, err
		}
		for _, obj := range page.Objects {
			if t, ok := parseManagedKey(m.cfg.Prefix, obj.Key); ok {
				out = append(out, managedObject{Key: obj.Key, Time: t})
			}
		}
		next := page.NextContinuationToken
		if next == "" {
			break
		}
		if next == token {
			return nil, errors.New("listing continuation token did not advance")
		}
		token = next
	}
	return out, nil
}

func utcDate(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func startOfISOWeek(t time.Time) time.Time {
	d := utcDate(t)
	daysSinceMonday := (int(d.Weekday()) + 6) % 7
	return d.AddDate(0, 0, -daysSinceMonday)
}

func startOfMonth(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func newerObject(a, b managedObject) bool {
	if a.Time.Equal(b.Time) {
		return a.Key > b.Key
	}
	return a.Time.After(b.Time)
}

func pickNewestPerGroup(groups map[time.Time]managedObject, obj managedObject, group time.Time) {
	if cur, ok := groups[group]; !ok || newerObject(obj, cur) {
		groups[group] = obj
	}
}

// retentionKeepSet computes the union of objects retained by the daily, weekly
// and monthly tiers at now (UTC) plus extraKeep (the newly uploaded object).
func retentionKeepSet(now time.Time, daily, weekly, monthly int, objs []managedObject, extraKeep string) map[string]bool {
	keep := make(map[string]bool)
	if extraKeep != "" {
		keep[extraKeep] = true
	}

	if daily > 0 {
		today := utcDate(now)
		windowStart := today.AddDate(0, 0, -(daily - 1))
		groups := make(map[time.Time]managedObject)
		for _, obj := range objs {
			day := utcDate(obj.Time)
			if day.Before(windowStart) || day.After(today) {
				continue
			}
			pickNewestPerGroup(groups, obj, day)
		}
		for _, obj := range groups {
			keep[obj.Key] = true
		}
	}

	if weekly > 0 {
		currentWeek := startOfISOWeek(now)
		windowStart := currentWeek.AddDate(0, 0, -7*(weekly-1))
		groups := make(map[time.Time]managedObject)
		for _, obj := range objs {
			week := startOfISOWeek(obj.Time)
			if week.Before(windowStart) || week.After(currentWeek) {
				continue
			}
			pickNewestPerGroup(groups, obj, week)
		}
		for _, obj := range groups {
			keep[obj.Key] = true
		}
	}

	if monthly > 0 {
		currentMonth := startOfMonth(now)
		windowStart := currentMonth.AddDate(0, -(monthly - 1), 0)
		groups := make(map[time.Time]managedObject)
		for _, obj := range objs {
			month := startOfMonth(obj.Time)
			if month.Before(windowStart) || month.After(currentMonth) {
				continue
			}
			pickNewestPerGroup(groups, obj, month)
		}
		for _, obj := range groups {
			keep[obj.Key] = true
		}
	}

	return keep
}

// cleanupRetention applies the retention policy after a successful upload. It
// returns the number of objects successfully deleted and a warning error if
// listing or deleting failed. Listing failures and delete failures never undo
// the backup itself; the next run retries cleanup.
func (m *Manager) cleanupRetention(ctx context.Context, keepKey string) (int, error) {
	objs, err := m.listManagedObjects(ctx)
	if err != nil {
		return 0, fmt.Errorf("list objects for retention: %w", err)
	}
	now := m.clock.Now().UTC()
	keep := retentionKeepSet(now, m.cfg.KeepDaily, m.cfg.KeepWeekly, m.cfg.KeepMonthly, objs, keepKey)

	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	deleted := 0
	var firstErr error
	for _, obj := range objs {
		if keep[obj.Key] {
			continue
		}
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		if m.s3 == nil {
			if firstErr == nil {
				firstErr = errors.New("s3 client is not configured")
			}
			break
		}
		if err := m.s3.DeleteObject(ctx, obj.Key); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("delete %s: %w", obj.Key, err)
			}
			continue
		}
		deleted++
	}
	return deleted, firstErr
}
