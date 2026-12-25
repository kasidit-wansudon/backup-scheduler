package backup

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

const stampLayout = "2006-01-02_150405"

type Tier string

const (
	Daily   Tier = "daily"
	Weekly  Tier = "weekly"
	Monthly Tier = "monthly"
)

// period names the day, ISO week or month a backup counts for.
func (t Tier) period(at time.Time) string {
	switch t {
	case Weekly:
		year, week := at.ISOWeek() // 1 January can belong to week 53 of last year
		return fmt.Sprintf("%d-W%02d", year, week)
	case Monthly:
		return at.Format("2006-01")
	}
	return at.Format(time.DateOnly)
}

// Object is a stored backup. Its key says everything:
//
//	weekly/shop_2026-04-11_020000.sql.gz
type Object struct {
	Key    string
	Size   int64
	Tier   Tier
	Source string
	At     time.Time
}

func objectKey(tier Tier, source string, at time.Time, ext string) string {
	return fmt.Sprintf("%s/%s_%s.%s", tier, source, at.Format(stampLayout), ext)
}

var keyPattern = regexp.MustCompile(`^(daily|weekly|monthly)/(.+)_(\d{4}-\d\d-\d\d_\d{6})\.(sql|tar)\.gz$`)

// parseKey reports false for anything this program did not write. The source is
// taken from the key as a whole: "shop" must never match a file of "shop_eu".
func parseKey(key string, size int64, loc *time.Location) (Object, bool) {
	m := keyPattern.FindStringSubmatch(key)
	if m == nil {
		return Object{}, false
	}
	at, err := time.ParseInLocation(stampLayout, m[3], loc)
	if err != nil {
		return Object{}, false
	}
	return Object{Key: key, Size: size, Tier: Tier(m[1]), Source: m[2], At: at}, true
}

type Catalog []Object

func (c Catalog) where(keep func(Object) bool) Catalog {
	var out Catalog
	for _, o := range c {
		if keep(o) {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b Object) int {
		return cmp.Or(b.At.Compare(a.At), cmp.Compare(a.Key, b.Key)) // newest first, daily before weekly
	})
	return out
}

// Of returns the backups of one source, newest first.
func (c Catalog) Of(source string) Catalog {
	return c.where(func(o Object) bool { return o.Source == source })
}

var datePattern = regexp.MustCompile(`^\d{4}-\d\d-\d\d(_\d{6})?$`)

// Pick returns the newest backup of a source, or the newest whose time starts
// with date ("2026-04-10" or "2026-04-10_020000").
func (c Catalog) Pick(source, date string) (Object, error) {
	if date != "" && !datePattern.MatchString(date) {
		// "2026-04-1" fits ten days, and the wrong one would be restored.
		return Object{}, fmt.Errorf("the date %q does not look like 2026-04-10 or 2026-04-10_020000", date)
	}
	all := c.Of(source)
	for _, o := range all {
		if strings.HasPrefix(o.At.Format(stampLayout), date) {
			return o, nil
		}
	}
	if len(all) == 0 {
		return Object{}, fmt.Errorf("there is no backup of %q", source)
	}
	return Object{}, fmt.Errorf("there is no backup of %q from %s; the newest is from %s",
		source, date, all[0].At.Format(stampLayout))
}

func (r Retention) keep(t Tier) int {
	switch t {
	case Weekly:
		return r.Weekly
	case Monthly:
		return r.Monthly
	}
	return r.Daily
}

// due lists the tiers a backup made now is stored in: always daily, and the
// first one of a week or month there too.
func (r Retention) due(c Catalog, source string, now time.Time) []Tier {
	tiers := []Tier{Daily}
	for _, t := range []Tier{Weekly, Monthly} {
		stored := slices.ContainsFunc(c, func(o Object) bool {
			return o.Source == source && o.Tier == t && t.period(o.At) == t.period(now)
		})
		if r.keep(t) > 0 && !stored {
			tiers = append(tiers, t)
		}
	}
	return tiers
}

// expired lists what rotation deletes. It counts periods, so seven runs by hand
// in one afternoon do not push a week of history out. A tier that is switched
// off is left alone, and so are files from the future: with a clock that was
// wrong once, they would otherwise count as the newest and expire the real ones.
func (r Retention) expired(c Catalog, source string, now time.Time) Catalog {
	var out Catalog
	for _, t := range []Tier{Daily, Weekly, Monthly} {
		if r.keep(t) == 0 {
			continue
		}
		kept := map[string]bool{}
		for _, o := range c.where(func(o Object) bool {
			return o.Source == source && o.Tier == t && !o.At.After(now)
		}) {
			p := t.period(o.At)
			if len(kept) < r.keep(t) {
				kept[p] = true
			}
			if !kept[p] {
				out = append(out, o)
			}
		}
	}
	return out
}
