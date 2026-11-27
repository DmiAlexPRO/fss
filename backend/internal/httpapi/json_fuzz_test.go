package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"fss/internal/config"
)

func FuzzAuthJSONRoundTrip(f *testing.F) {
	api := &API{authLimits: config.DefaultAuthLimits()}
	for _, seed := range []string{"", " пароль 🔑 ", `\uD800`, `\\uD800`, "\x00\n\t", "𐀀�", `\"\\`} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, value string) {
		if !utf8.ValidString(value) || len(value) > 1024 {
			t.Skip()
		}
		body, err := json.Marshal(map[string]string{"password": value})
		if err != nil {
			t.Fatal(err)
		}

		r := httptest.NewRequest("POST", "/api/sessions/query", strings.NewReader(string(body)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		var decoded string
		if !api.readAuthBody(w, r, map[string]any{"password": &decoded}) || decoded != value {
			t.Fatal("valid JSON changed the exact Unicode password")
		}
	})
}
