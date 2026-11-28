package files

import (
	"encoding/base64"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxCursorLength = 64

var errPageRequest = errors.New("invalid page request")

type pageKey struct {
	UploadDate time.Time
	ID         int64
}

type FilePage struct {
	Items      []FileMeta `json:"items"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

func encodeCursor(k pageKey) string {
	raw := strconv.FormatInt(k.UploadDate.UnixMicro(), 10) + "." + strconv.FormatInt(k.ID, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(cursor string) (pageKey, error) {
	if cursor == "" || len(cursor) > maxCursorLength {
		return pageKey{}, errPageRequest
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil {
		return pageKey{}, errPageRequest
	}
	micros, id, ok := strings.Cut(string(raw), ".")
	if !ok {
		return pageKey{}, errPageRequest
	}
	at, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return pageKey{}, errPageRequest
	}
	key := pageKey{UploadDate: time.UnixMicro(at).UTC()}
	key.ID, err = strconv.ParseInt(id, 10, 64)
	if err != nil || key.ID < 1 || key.ID > maxJSONSafeInteger || encodeCursor(key) != cursor {
		return pageKey{}, errPageRequest
	}
	return key, nil
}

func parsePageQuery(query url.Values, pageSize int) (limit int, after *pageKey, err error) {
	if len(query["limit"]) > 1 || len(query["cursor"]) > 1 {
		return 0, nil, errPageRequest
	}
	limit = pageSize
	if query.Has("limit") {
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > pageSize || strconv.Itoa(limit) != query.Get("limit") {
			return 0, nil, errPageRequest
		}
	}
	if query.Has("cursor") {
		key, err := decodeCursor(query.Get("cursor"))
		if err != nil {
			return 0, nil, err
		}
		after = &key
	}
	return limit, after, nil
}
