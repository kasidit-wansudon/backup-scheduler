package backup

import (
	"slices"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, time.UTC)
	if err != nil {
		panic(err)
	}
	return t
}

func stored(tier Tier, source string, times ...string) (c Catalog) {
	for _, s := range times {
		o, ok := parseKey(objectKey(tier, source, at(s), "sql.gz"), 1, time.UTC)
		if !ok {
			panic(s)
		}
		c = append(c, o)
	}
	return c
}

func keys(c Catalog) []string {
	out := []string{}
	for _, o := range c {
		out = append(out, o.Key)
	}
	slices.Sort(out)
	return out
}

func TestRotationTouchesOnlyItsOwnSource(t *testing.T) {
	c := slices.Concat(
		stored(Daily, "shop", "2026-04-10 02:00", "2026-04-11 02:00"),
		stored(Daily, "shop_eu", "2026-04-01 02:00", "2026-04-02 02:00"),
		stored(Daily, "shop_2026-04-01_020000", "2026-04-01 02:00"),
	)
	got := keys(Retention{Daily: 1}.expired(c, "shop", at("2026-04-11 02:00")))
	if want := []string{"daily/shop_2026-04-10_020000.sql.gz"}; !slices.Equal(got, want) {
		t.Fatalf("deleted %v, want %v", got, want)
	}
}

func TestForeignFilesAreNotBackups(t *testing.T) {
	for _, key := range []string{
		"daily/notes.txt", "shop_2026-04-10_020000.sql.gz", "yearly/shop_2026-04-10_020000.sql.gz",
		"daily/shop_2026-04-10_020000.sql.gz.sha256", "daily/shop_2026-13-10_020000.sql.gz", "daily/_2026-04-10_020000.sql.gz",
	} {
		if o, ok := parseKey(key, 1, time.UTC); ok {
			t.Errorf("%s was read as %+v", key, o)
		}
	}
}

func TestManyRunsInOneDayDoNotPushOutHistory(t *testing.T) {
	c := stored(Daily, "shop", "2026-04-08 02:00", "2026-04-09 02:00", "2026-04-10 02:00",
		"2026-04-11 09:00", "2026-04-11 09:05", "2026-04-11 09:10", "2026-04-11 09:15")
	got := keys(Retention{Daily: 3}.expired(c, "shop", at("2026-04-11 09:15")))
	if want := []string{"daily/shop_2026-04-08_020000.sql.gz"}; !slices.Equal(got, want) {
		t.Fatalf("deleted %v, want %v", got, want)
	}
}

func TestRotationWithoutARecentBackup(t *testing.T) {
	// Counting days that have a backup, not days on the calendar: after a month
	// of failures the last good ones must still be there.
	c := stored(Daily, "shop", "2026-01-01 02:00", "2026-01-02 02:00")
	if got := (Retention{Daily: 2}).expired(c, "shop", at("2026-04-11 02:00")); len(got) != 0 {
		t.Fatalf("deleted %v", keys(got))
	}
}

func TestSwitchedOffTierIsLeftAlone(t *testing.T) {
	c := stored(Weekly, "shop", "2026-03-01 02:00", "2026-03-10 02:00")
	r := Retention{Daily: 1}
	if got := r.expired(c, "shop", at("2026-04-11 02:00")); len(got) != 0 {
		t.Fatalf("weekly: 0 deleted %v", keys(got))
	}
	if got := r.due(c, "shop", at("2026-04-11 02:00")); !slices.Equal(got, []Tier{Daily}) {
		t.Fatalf("stored in %v", got)
	}
}

func TestBackupsFromTheFutureDoNotExpireRealOnes(t *testing.T) {
	c := stored(Daily, "shop", "2026-04-10 02:00", "2026-04-11 02:00", "2036-01-01 02:00", "2036-01-02 02:00")
	if got := (Retention{Daily: 2}).expired(c, "shop", at("2026-04-11 02:00")); len(got) != 0 {
		t.Fatalf("deleted %v", keys(got))
	}
}

func TestDueOncePerWeekAndMonth(t *testing.T) {
	r := Retention{Daily: 7, Weekly: 4, Monthly: 3}
	c := slices.Concat(stored(Weekly, "shop", "2026-12-28 02:00"), stored(Monthly, "shop", "2026-12-01 02:00"),
		stored(Weekly, "other", "2027-01-04 02:00"))
	for now, want := range map[string][]Tier{
		"2026-12-31 02:00": {Daily},
		"2027-01-01 02:00": {Daily, Monthly}, // a new month, but still ISO week 2026-W53
		"2027-01-03 02:00": {Daily, Monthly},
		"2027-01-04 02:00": {Daily, Weekly, Monthly}, // Monday; what "other" has does not count
	} {
		if got := r.due(c, "shop", at(now)); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", now, got, want)
		}
	}
}

func TestPick(t *testing.T) {
	c := slices.Concat(stored(Weekly, "shop", "2026-04-06 02:00"),
		stored(Daily, "shop", "2026-04-10 02:00", "2026-04-10 14:30", "2026-04-11 02:00"),
		stored(Daily, "shop_eu", "2026-04-12 02:00"))
	for date, want := range map[string]string{
		"":                  "daily/shop_2026-04-11_020000.sql.gz",
		"2026-04-10":        "daily/shop_2026-04-10_143000.sql.gz",
		"2026-04-10_020000": "daily/shop_2026-04-10_020000.sql.gz",
		"2026-04-06":        "weekly/shop_2026-04-06_020000.sql.gz",
	} {
		if o, err := c.Pick("shop", date); err != nil || o.Key != want {
			t.Errorf("%q: %s %v, want %s", date, o.Key, err, want)
		}
	}
	if _, err := c.Pick("shop", "2026-04-12"); err == nil {
		t.Error("found a backup of another source")
	}
	for _, date := range []string{"2026-04-1", "2026", "2026-04-10_02", "10.04.2026"} {
		if o, err := c.Pick("shop", date); err == nil {
			t.Errorf("%q: guessed %s", date, o.Key)
		}
	}
}
