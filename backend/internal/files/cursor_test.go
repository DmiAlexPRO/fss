package files

import (
	"encoding/base64"
	"net/url"
	"testing"
	"time"
)

func TestCursorRoundTrip(t *testing.T) {
	key := pageKey{UploadDate: time.Date(2026, 11, 28, 10, 30, 0, 123456000, time.UTC), ID: 42}
	got, err := decodeCursor(encodeCursor(key))
	if err != nil || got != key {
		t.Fatalf("cursor round trip got %+v: %v", got, err)
	}
}

func TestRejectMalformedCursor(t *testing.T) {
	encode := func(raw string) string { return base64.RawURLEncoding.EncodeToString([]byte(raw)) }
	for _, cursor := range []string{
		"",
		"%%%",
		base64.URLEncoding.EncodeToString([]byte("1.23")),
		encode("1"),
		encode("1.0"),
		encode("1.-2"),
		encode("1.9007199254740992"),
		encode("x.2"),
		encode("01.2"),
		encode("1.2.3"),
		encode(" 1.2"),
		encode("1.2") + "A",
		encode("1700000000000000.12345678901234567890123456789012345678901"),
	} {
		if _, err := decodeCursor(cursor); err == nil {
			t.Errorf("cursor %q accepted", cursor)
		}
	}
}

func TestPageQuery(t *testing.T) {
	cursor := encodeCursor(pageKey{UploadDate: time.UnixMicro(1).UTC(), ID: 7})
	for _, c := range []struct {
		query     string
		limit     int
		hasCursor bool
	}{
		{"", 20, false},
		{"limit=1", 1, false},
		{"limit=20&cursor=" + cursor, 20, true},
	} {
		query, _ := url.ParseQuery(c.query)
		limit, after, err := parsePageQuery(query, 20)
		if err != nil || limit != c.limit || (after != nil) != c.hasCursor {
			t.Errorf("query %q: limit=%d after=%v err=%v", c.query, limit, after, err)
		}
	}
	for _, raw := range []string{
		"limit=0", "limit=21", "limit=-1", "limit=1.5", "limit=", "limit=01", "limit=1&limit=2",
		"cursor=", "cursor=bad!", "cursor=" + cursor + "&cursor=" + cursor,
	} {
		query, _ := url.ParseQuery(raw)
		if _, _, err := parsePageQuery(query, 20); err == nil {
			t.Errorf("query %q accepted", raw)
		}
	}
}
