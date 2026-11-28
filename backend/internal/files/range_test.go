package files

import "testing"

func TestSingleRange(t *testing.T) {
	for _, c := range []struct {
		header       string
		size         int64
		start, count int64
		ok           bool
	}{
		{"bytes=0-9", 100, 0, 10, true},
		{"bytes=90-", 100, 90, 10, true},
		{"bytes=-15", 100, 85, 15, true},
		{"bytes=-500", 100, 0, 100, true},
		{"bytes=50-1000", 100, 50, 50, true},
		{"bytes=100-", 100, 0, 0, true},
		{"bytes=-0", 100, 0, 0, true},
		{"bytes=0-", 0, 0, 0, true},
		{"bytes=5-1", 100, 0, 0, false},
		{"bytes=0-1,5-6", 100, 0, 0, false},
		{"items=0-1", 100, 0, 0, false},
		{"bytes=a-b", 100, 0, 0, false},
		{"bytes=-", 100, 0, 0, false},
	} {
		start, count, ok := singleRange(c.header, c.size)
		if start != c.start || count != c.count || ok != c.ok {
			t.Errorf("%q of %d: got %d,%d,%v", c.header, c.size, start, count, ok)
		}
	}
}
